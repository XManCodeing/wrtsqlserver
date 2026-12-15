package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"reflect"
	"sort"
	"time"
)

const (
	connectivityInterval = time.Hour
	connectivityWindow   = 24 * time.Hour
)

// ProxyConnectivity describes TCP connection and SOCKS authentication, before target CONNECT.
// LatencyMs includes endpoint dialing and authentication; Error never contains credentials.
type ProxyConnectivity struct {
	OK        bool   `json:"ok"`
	LatencyMs int64  `json:"latencyMs"`
	Error     string `json:"error,omitempty"`
	Mixed     bool   `json:"mixed,omitempty"`
}

// ConnectivityPoint keeps the latest TCP result and real forwarding counts for one hour.
// Neither hourly nor manual tests contribute to business traffic counts.
type ConnectivityPoint struct {
	CheckedAt int64              `json:"checkedAt"`
	OK        bool               `json:"ok"`
	LatencyMs int64              `json:"latencyMs"`
	Error     string             `json:"error,omitempty"`
	Proxy     *ProxyConnectivity `json:"proxy,omitempty"`
	Manual    bool               `json:"manual,omitempty"`
	Automatic bool               `json:"automatic,omitempty"`
	Mixed     bool               `json:"mixed,omitempty"`
	Attempts  int                `json:"attempts"`
	Successes int                `json:"successes"`
}

// ConnectivityResponse contains actual samples only; missing hours remain absent.
type ConnectivityResponse struct {
	ServerTime      int64                          `json:"serverTime"`
	IntervalSeconds int                            `json:"intervalSeconds"`
	WindowSeconds   int                            `json:"windowSeconds"`
	Histories       map[string][]ConnectivityPoint `json:"histories"`
}

// connectivityChanged returns whether an edit resets history; enable-only changes retain it.
func connectivityChanged(previous, next Mapping, oldProxy, newProxy Proxy) bool {
	previous.Enabled = next.Enabled
	return !reflect.DeepEqual(previous, next) || !reflect.DeepEqual(oldProxy, newProxy)
}

// startConnectivity runs once per listener generation. No startup or catch-up probes.
func (runtime *Runtime) startConnectivity(slots chan struct{}, interval time.Duration) {
	if runtime.view().Status != "running" {
		return
	}
	runtime.wait.Add(1)
	go func() {
		defer runtime.wait.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-runtime.ctx.Done():
				return
			case <-ticker.C:
			}
			select {
			case <-runtime.ctx.Done():
				return
			case slots <- struct{}{}:
			}
			if runtime.view().Status != "running" {
				<-slots
				return
			}
			runtime.probeConnectivity(runtime.ctx, false)
			<-slots
		}
	}()
}

// connectUpstream uses the mapping's actual direct or SOCKS5 route. The caller owns the stream.
func (runtime *Runtime) connectUpstream(parent context.Context) (net.Conn, ConnectivityPoint, error) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	connection, proxy, err := dialUpstreamWithMetrics(ctx, runtime.proxy, runtime.mapping.TargetHost, runtime.mapping.TargetPort)
	finished := time.Now()
	point := ConnectivityPoint{CheckedAt: finished.UnixMilli(), OK: err == nil, LatencyMs: finished.Sub(started).Milliseconds()}
	if runtime.proxy.Host != "" {
		point.Proxy = &proxy
	}
	if err != nil {
		point.Error = err.Error()
	}
	return connection, point, err
}

// recordConnectivity never takes app.mu: reconcile holds it while waiting for forwarding to stop.
func (runtime *Runtime) recordConnectivity(point ConnectivityPoint) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.stopped {
		return
	}
	if !point.Manual && !point.Automatic {
		point.Attempts = 1
		if point.OK {
			point.Successes = 1
		}
	}
	runtime.history = upsertConnectivity(runtime.history, point, time.Now())
}

// Keep the current hour and the preceding 23 hourly buckets, matching the panel.
func connectivityCutoff(now time.Time) int64 {
	return now.Truncate(connectivityInterval).Add(connectivityInterval - connectivityWindow).UnixMilli()
}

func pruneConnectivity(points []ConnectivityPoint, now time.Time) []ConnectivityPoint {
	cutoff := connectivityCutoff(now)
	first := sort.Search(len(points), func(index int) bool { return points[index].CheckedAt >= cutoff })
	return points[first:]
}

// Concurrent dials can finish out of order. Count them all, but keep only the latest detail.
func upsertConnectivity(points []ConnectivityPoint, point ConnectivityPoint, now time.Time) []ConnectivityPoint {
	points = pruneConnectivity(points, now)
	if point.CheckedAt < connectivityCutoff(now) {
		return points
	}
	bucket := point.CheckedAt / connectivityInterval.Milliseconds()
	index := sort.Search(len(points), func(index int) bool {
		return points[index].CheckedAt/connectivityInterval.Milliseconds() >= bucket
	})
	if index < len(points) && points[index].CheckedAt/connectivityInterval.Milliseconds() == bucket {
		previous := points[index]
		if point.CheckedAt < previous.CheckedAt {
			point, previous = previous, point
		}
		point.Mixed = point.Mixed || previous.Mixed || point.OK != previous.OK
		if point.Proxy != nil && previous.Proxy != nil {
			proxy := *point.Proxy
			proxy.Mixed = proxy.Mixed || previous.Proxy.Mixed || proxy.OK != previous.Proxy.OK
			point.Proxy = &proxy
		}
		point.Attempts += previous.Attempts
		point.Successes += previous.Successes
		points[index] = point
	} else {
		points = append(points, ConnectivityPoint{})
		copy(points[index+1:], points[index:])
		points[index] = point
	}
	return pruneConnectivity(points, now)
}

// historySnapshot returns a detached, chronological array. Empty histories encode as [].
func (runtime *Runtime) historySnapshot(now time.Time) []ConnectivityPoint {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	runtime.history = pruneConnectivity(runtime.history, now)
	points := append([]ConnectivityPoint{}, runtime.history...)
	for i := range points {
		if points[i].Proxy != nil {
			proxy := *points[i].Proxy
			points[i].Proxy = &proxy
		}
	}
	return points
}

func (app *App) connectivitySnapshot(now time.Time) ConnectivityResponse {
	app.mu.Lock()
	defer app.mu.Unlock()
	response := ConnectivityResponse{
		ServerTime:      now.UnixMilli(),
		IntervalSeconds: int(connectivityInterval / time.Second),
		WindowSeconds:   int(connectivityWindow / time.Second),
		Histories:       make(map[string][]ConnectivityPoint),
	}
	for _, mapping := range app.cfg.Mappings {
		response.Histories[mapping.ID] = app.runtimes[mapping.ID].historySnapshot(now)
	}
	return response
}

// manualConnectivity links request cancellation with the runtime's edit/shutdown lifecycle.
func (app *App) manualConnectivity(writer http.ResponseWriter, request *http.Request, runtime *Runtime) {
	ctx, cancel := context.WithCancel(request.Context())
	stopCancel := context.AfterFunc(runtime.ctx, cancel)
	defer stopCancel()
	defer cancel()
	if runtime.ctx.Err() != nil {
		cancel()
	}
	writeJSON(writer, 200, runtime.probeConnectivity(ctx, true))
}

// probeConnectivity only checks TCP reachability, not database authentication.
func (runtime *Runtime) probeConnectivity(ctx context.Context, manual bool) ConnectivityPoint {
	connection, point, err := runtime.connectUpstream(ctx)
	if err == nil {
		if err := connection.Close(); err != nil {
			log.Printf("mapping %s probe connection cleanup failed", runtime.mapping.ID)
		}
	}
	point.Manual, point.Automatic = manual, !manual
	if ctx.Err() == nil {
		runtime.recordConnectivity(point)
	}
	return point
}
