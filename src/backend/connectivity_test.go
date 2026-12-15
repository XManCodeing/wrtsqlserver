package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"time"
)

// TestConnectivityRetention checks pruning, ordering, and simultaneous real and manual results.
func TestConnectivityRetention(t *testing.T) {
	now := time.Date(2026, 12, 15, 16, 30, 0, 0, time.UTC)
	points := []ConnectivityPoint{}
	for hour := 28; hour >= 0; hour-- {
		point := ConnectivityPoint{CheckedAt: now.Add(-time.Duration(hour) * time.Hour).UnixMilli(), OK: true}
		points = upsertConnectivity(points, point, now)
	}
	if len(points) != 24 || points[0].CheckedAt != now.Add(-23*time.Hour).UnixMilli() {
		t.Fatalf("incorrect hourly retention: %d points", len(points))
	}
	latest := ConnectivityPoint{CheckedAt: now.Add(time.Second).UnixMilli(), Error: "unavailable", LatencyMs: 12, Attempts: 1}
	points = upsertConnectivity(points, latest, now.Add(time.Second))
	points = upsertConnectivity(points, ConnectivityPoint{CheckedAt: now.UnixMilli(), OK: true, Attempts: 1, Successes: 1}, now.Add(time.Second))
	latest.Attempts, latest.Successes, latest.Mixed = 2, 1, true
	if len(points) != 24 || points[len(points)-1] != latest {
		t.Fatal("late result lost counts or overwrote the last result")
	}
	manual := ConnectivityPoint{CheckedAt: now.Add(2 * time.Second).UnixMilli(), Manual: true, OK: true}
	points = upsertConnectivity(points, manual, now.Add(2*time.Second))
	manual.Attempts, manual.Successes, manual.Mixed = 2, 1, true
	if points[len(points)-1] != manual {
		t.Fatal("manual test changed forwarding counts")
	}
	points = upsertConnectivity(points, ConnectivityPoint{CheckedAt: now.Add(-24 * time.Hour).UnixMilli()}, now)
	if len(points) != 24 || len(pruneConnectivity(points, now.Add(24*time.Hour))) != 0 {
		t.Fatal("expired samples remain")
	}
}

func installConnectivityMapping(t *testing.T, app *App, proxy Proxy, enabled bool) *Runtime {
	t.Helper()
	mapping := Mapping{ID: "history-mapping", Name: "history", ListenHost: "127.0.0.1", TargetHost: "db.internal", TargetPort: 5432, ProxyID: proxy.ID, Enabled: enabled, MaxConnections: 8, AllowedCIDRs: []string{"127.0.0.1/32"}}
	app.mu.Lock()
	defer app.mu.Unlock()
	previous := app.cfg
	app.cfg.Proxies = []Proxy{proxy}
	app.cfg.Mappings = []Mapping{mapping}
	app.reconcile(previous, "")
	return app.runtimes[mapping.ID]
}

// Use a short interval and a local SOCKS server, never a production database.
func TestConnectivityHourlyProbe(t *testing.T) {
	proxy, names := fakeSOCKS(t, "", "")
	app := testApp(t)
	mapping := Mapping{ID: "hourly", ListenHost: "127.0.0.1", TargetHost: "db.internal", TargetPort: 5432, ProxyID: proxy.ID, Enabled: true}
	runtime := newRuntime(mapping, proxy, app.slots, &app.active, nil, nil)
	defer runtime.Stop()
	started := time.Now()
	const interval = 50 * time.Millisecond
	runtime.startConnectivity(app.probeSlots, interval)
	for i := 1; i <= 2; i++ {
		select {
		case name := <-names:
			if name != "db.internal:5432" || time.Since(started) < time.Duration(i)*interval {
				t.Fatal("unexpected target or early probe", name)
			}
		case <-time.After(time.Second):
			t.Fatal("missing scheduled probe")
		}
	}
	runtime.Stop()
	points := runtime.historySnapshot(time.Now())
	if len(points) == 0 || len(app.probeSlots) != 0 {
		t.Fatal("missing history or leaked probe slot")
	}
	for _, point := range points {
		if !point.Automatic || point.Manual || !point.OK || point.Proxy == nil || !point.Proxy.OK || point.Attempts != 0 || point.Successes != 0 {
			t.Fatal("unexpected probe metrics", point)
		}
	}
}

func TestConnectivityMixedResults(t *testing.T) {
	now := time.Now().Truncate(time.Hour).Add(time.Minute)
	points := []ConnectivityPoint{{CheckedAt: now.UnixMilli() - 1, OK: false, Proxy: &ProxyConnectivity{OK: true}, Attempts: 1}}
	points = upsertConnectivity(points, ConnectivityPoint{CheckedAt: now.UnixMilli(), Automatic: true, OK: true, Proxy: &ProxyConnectivity{OK: true}}, now)
	if len(points) != 1 || !points[0].Mixed || points[0].Proxy.Mixed || points[0].Attempts != 1 || points[0].Successes != 0 {
		t.Fatal("automatic probe hid an earlier forwarding failure or changed counts", points)
	}
}

// Startup and reading history must not trigger a probe before the first hour.
func TestConnectivityDirectStartupAndManual(t *testing.T) {
	target, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	app := testApp(t)
	reserved, port := reserveFirewallPort(t)
	reserved.Close()
	mapping := Mapping{ID: "direct", Name: "direct", ListenHost: "127.0.0.1", ListenPort: port, TargetHost: "127.0.0.1", TargetPort: target.Addr().(*net.TCPAddr).Port, Enabled: true, MaxConnections: 8, AllowedCIDRs: []string{"127.0.0.1/32"}}
	app.Close()
	if err := app.store.Save(Config{Mappings: []Mapping{mapping}}); err != nil {
		t.Fatal(err)
	}
	restarted, err := newApp(app.store, "test-password-long", app.apiAddr, "", 32)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	runtime := restarted.runtimes[mapping.ID]
	if runtime.view().Status != "running" {
		t.Fatal(runtime.view())
	}
	assertIdle := func() {
		t.Helper()
		target.SetDeadline(time.Now().Add(100 * time.Millisecond))
		connection, err := target.Accept()
		if err == nil {
			connection.Close()
			t.Fatal("unexpected extra target connection")
		}
		if e, ok := err.(net.Error); !ok || !e.Timeout() {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if len(restarted.connectivitySnapshot(time.Now()).Histories[mapping.ID]) != 0 {
			t.Fatal("fabricated history at startup")
		}
	}
	assertIdle()
	client := connectRuntime(t, runtime)
	target.SetDeadline(time.Now().Add(time.Second))
	peer, err := target.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if _, err := peer.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(client, buf); err != nil || string(buf) != "hello" {
		t.Fatal("server-first payload lost", err)
	}
	points := runtime.historySnapshot(time.Now())
	if len(points) != 1 || !points[0].OK || points[0].Manual || points[0].Attempts != 1 || points[0].Successes != 1 || points[0].Proxy != nil {
		t.Fatal("incorrect passive direct history", points)
	}
	cookie, csrf := loginTest(t, restarted)
	response := requestAPI(restarted, "POST", "/api/mappings/direct/test", "", cookie, csrf)
	var point ConnectivityPoint
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &point) != nil || !point.OK || !point.Manual || point.Proxy != nil {
		t.Fatal(response.Body.String())
	}
	target.SetDeadline(time.Now().Add(time.Second))
	probe, err := target.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	probe.SetDeadline(time.Now().Add(time.Second))
	if n, err := probe.Read(buf); n != 0 || err != io.EOF {
		t.Fatal("manual test sent data or left socket open", n, err)
	}
	assertIdle()
}

func TestConnectivityPassiveSOCKSAndEdits(t *testing.T) {
	proxy, names := fakeSOCKS(t, "", "")
	app := testApp(t)
	runtime := installConnectivityMapping(t, app, proxy, true)
	select {
	case <-names:
		t.Fatal("idle mapping opened SOCKS CONNECT")
	case <-time.After(100 * time.Millisecond):
	}
	assertEcho(t, connectRuntime(t, runtime))
	if len(names) != 1 || <-names != "db.internal:5432" {
		t.Fatal("expected exactly one SOCKS CONNECT for actual traffic")
	}
	id := runtime.mapping.ID
	points := app.connectivitySnapshot(time.Now()).Histories[id]
	if len(points) != 1 || !points[0].OK || points[0].Proxy == nil || !points[0].Proxy.OK || points[0].Attempts != 1 || points[0].Successes != 1 {
		t.Fatal("missing passive SOCKS measurement", points)
	}
	points[0].Proxy.OK = false
	app.mu.Lock()
	previous := cloneConfig(app.cfg)
	app.cfg.Mappings[0].Enabled = false
	app.reconcile(previous, "")
	disabled := app.runtimes[id]
	app.mu.Unlock()
	runtime.recordConnectivity(ConnectivityPoint{CheckedAt: time.Now().UnixMilli()})
	if points := disabled.historySnapshot(time.Now()); len(points) != 1 || !points[0].Proxy.OK || points[0].Attempts != 1 {
		t.Fatal("disable lost history or stale generation modified it", points)
	}
	app.mu.Lock()
	previous = cloneConfig(app.cfg)
	app.cfg.Mappings[0].TargetHost = "changed.internal"
	app.reconcile(previous, "")
	replacement := app.runtimes[id]
	app.mu.Unlock()
	if len(replacement.historySnapshot(time.Now())) != 0 {
		t.Fatal("target edit retained history")
	}
	replacement.recordConnectivity(ConnectivityPoint{CheckedAt: time.Now().UnixMilli(), OK: true})
	app.mu.Lock()
	previous = cloneConfig(app.cfg)
	app.cfg.Proxies[0].Password = "changed-test-password"
	app.reconcile(previous, "")
	app.mu.Unlock()
	if len(app.connectivitySnapshot(time.Now()).Histories[id]) != 0 {
		t.Fatal("proxy edit retained history")
	}
	app.mu.Lock()
	previous = cloneConfig(app.cfg)
	app.cfg.Mappings = nil
	app.reconcile(previous, "")
	app.mu.Unlock()
	if len(app.connectivitySnapshot(time.Now()).Histories) != 0 {
		t.Fatal("deleted mapping remains in history")
	}
}

func TestConnectivityPassiveFailure(t *testing.T) {
	proxy, _ := fakeSOCKSWithHandler(t, "", "", func(c net.Conn, user, password string, names chan<- string) {
		fakeHandshake(metricsTestConn{Conn: c, reject: true}, user, password, names)
	})
	app := testApp(t)
	runtime := installConnectivityMapping(t, app, proxy, true)
	client := connectRuntime(t, runtime)
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatal(err)
	}
	points := runtime.historySnapshot(time.Now())
	if len(points) != 1 || points[0].OK || !points[0].Proxy.OK || points[0].Attempts != 1 || points[0].Successes != 0 || points[0].Error == "" {
		t.Fatal("missing failed forwarding result", points)
	}
}

func TestConnectivityAPIAuthAndManual(t *testing.T) {
	proxy, names := fakeSOCKS(t, "", "")
	app := testApp(t)
	runtime := installConnectivityMapping(t, app, proxy, false)
	if response := requestAPI(app, "GET", "/api/connectivity", "", nil, ""); response.Code != 401 {
		t.Fatal("anonymous history access", response.Code)
	}
	cookie, csrf := loginTest(t, app)
	response := requestAPI(app, "GET", "/api/connectivity", "", cookie, "")
	var snapshot ConnectivityResponse
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &snapshot) != nil {
		t.Fatal("authenticated history failed", response.Body.String())
	}
	if snapshot.ServerTime < app.started.UnixMilli() || snapshot.IntervalSeconds != 3600 || snapshot.WindowSeconds != 86400 || snapshot.Histories[runtime.mapping.ID] == nil {
		t.Fatal("incorrect contract or null empty history", response.Body.String())
	}
	request := httptest.NewRequest("GET", "http://localhost/api/connectivity", nil)
	request.AddCookie(cookie)
	request.Header.Set("Origin", "https://evil.example")
	recorder := httptest.NewRecorder()
	app.ServeHTTP(recorder, request)
	if recorder.Code != 403 {
		t.Fatal("cross-origin history accepted", recorder.Code)
	}
	response = requestAPI(app, "POST", "/api/mappings/"+runtime.mapping.ID+"/test", "", cookie, csrf)
	if response.Code != 200 || len(names) != 1 {
		t.Fatal("expected one explicit test", response.Body.String())
	}
	points := runtime.historySnapshot(time.Now())
	if len(points) != 1 || !points[0].OK || !points[0].Proxy.OK || !points[0].Manual || points[0].Attempts != 0 {
		t.Fatal("manual test not distinguished from real traffic", points)
	}
	for i := 0; i < cap(app.testSlots); i++ {
		app.testSlots <- struct{}{}
	}
	response = requestAPI(app, "POST", "/api/mappings/"+runtime.mapping.ID+"/test", "", cookie, csrf)
	if response.Code != 429 || len(names) != 1 {
		t.Fatal("manual test bypassed concurrency limit", response.Code)
	}
}

func TestConnectivityStopCancelsManualTest(t *testing.T) {
	started := make(chan struct{})
	proxy, _ := fakeSOCKSWithHandler(t, "", "", func(c net.Conn, _, _ string, _ chan<- string) {
		close(started)
		_, _ = io.Copy(io.Discard, c)
	})
	app := testApp(t)
	runtime := installConnectivityMapping(t, app, proxy, true)
	cookie, csrf := loginTest(t, app)
	done := make(chan struct{})
	go func() {
		defer close(done)
		requestAPI(app, "POST", "/api/mappings/"+runtime.mapping.ID+"/test", "", cookie, csrf)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("manual test did not start")
	}
	app.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("manual test not canceled")
	}
	if len(runtime.historySnapshot(time.Now())) != 0 || len(app.testSlots) != 0 {
		t.Fatal("canceled test recorded downtime or leaked a slot")
	}
}
