package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"opernwrtdocker/backend/internal/devtunnel"
)

const draftTarget = "192.168.50.2:8080"
const tunnelTestBase = "/api/dev-tunnels"

func TestRedactTunnelDisplay(t *testing.T) {
	if got := redactTunnelDomain("ddns.njing.top"); got != "d**s.nj**g.top" {
		t.Fatal(got)
	}
	if got := redactTunnelServer("106.14.168.217:17001"); got != "106.***.***.217:17001" {
		t.Fatal(got)
	}
	if redactTunnelDomain("") != "" || redactTunnelServer("") != "" {
		t.Fatal("empty inputs must stay empty")
	}
}

type fakeTunnelIPC struct {
	mu          sync.Mutex
	calls       []devtunnel.Request
	unavailable bool
	holdDisable bool
	s           devtunnel.Status
}

// invoke accepts only bounded requests and records synthetic calls; no dial, subprocess or host target is used.
func (f *fakeTunnelIPC) invoke(ctx context.Context, q devtunnel.Request) (devtunnel.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, q)
	if _, ok := ctx.Deadline(); !ok || f.unavailable {
		return devtunnel.Status{}, errTunnelIPC
	}
	switch q.Action {
	case "reset":
		f.s = devtunnel.Status{Boot: q.Boot, Isolated: true, Targets: []string{draftTarget}, Projects: map[string]devtunnel.ProjectStatus{}}
	case "enable":
		f.s.Enabled = true
	case "disable":
		if !f.holdDisable {
			f.s.Enabled = false
			clear(f.s.Projects)
		}
	case "open":
		f.s.Projects[q.ProjectID] = devtunnel.ProjectStatus{State: "open", ExpiresAt: time.Now().Unix() + q.DurationSeconds}
	case "close":
		delete(f.s.Projects, q.ProjectID)
	}
	return f.s, nil
}

func tunnelTestApp(t *testing.T) (*App, *fakeTunnelIPC, *http.Cookie, string) {
	t.Helper()
	store, err := newStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := new(fakeTunnelIPC)
	app, err := newAppWithTunnelIPC(store, "test-password-long", "127.0.0.1:8080", "", 32, f.invoke)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	cookie, csrf := loginTest(t, app)
	return app, f, cookie, csrf
}

func tunnelPost(t *testing.T, app *App, c *http.Cookie, csrf, action string, body any, want int) tunnelView {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	res := requestAPI(app, "POST", tunnelTestBase+"/"+action, string(b), c, csrf)
	if res.Code != want {
		t.Fatalf("%s: got %d, want %d: %s", action, res.Code, want, res.Body.String())
	}
	var view tunnelView
	if want == 200 && json.Unmarshal(res.Body.Bytes(), &view) != nil {
		t.Fatalf("%s invalid snapshot", action)
	}
	return view
}

// confirmedOpen copies only the project identity and revision shown to the caller.
func confirmedOpen(p tunnelViewProject) map[string]string {
	return map[string]string{"id": p.ID, "openRevision": p.OpenRevision}
}

func TestDevTunnelLegacyStorageAndAuth(t *testing.T) {
	app, f, cookie, csrf := tunnelTestApp(t)
	if err := app.store.Save(app.cfg); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(app.store.directory, "config.enc")
	before, err := os.ReadFile(legacy)
	if err != nil {
		t.Fatal(err)
	}
	dir := app.devTunnels.dir
	if r := requestAPI(app, "GET", tunnelTestBase, "", nil, ""); r.Code != 401 {
		t.Fatal(r.Code)
	}
	if r := requestAPI(app, "GET", tunnelTestBase, "", cookie, ""); r.Code != 200 || strings.Contains(r.Body.String(), "null") {
		t.Fatal(r.Code, r.Body.String())
	}
	tunnelPost(t, app, cookie, "", "save-server", map[string]string{}, 403)
	tunnelPost(t, app, cookie, csrf, "enable", map[string]string{"unknown": "x"}, 400)
	if _, err = os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy read created tunnel store: %v", err)
	}
	token := "synthetic-test-token-42"
	v := tunnelPost(t, app, cookie, csrf, "save-server", map[string]string{"server": "192.168.50.1:7000", "token": token}, 200)
	if !v.TokenSet || v.Enabled {
		t.Fatal("unexpected saved state")
	}
	p := tunnelProject{Name: "draft", Target: draftTarget, DurationMinutes: 30}
	v = tunnelPost(t, app, cookie, csrf, "save-project", p, 200)
	p.ID = v.Projects[0].ID
	if p.ID == "" || v.Projects[0].State != "closed" {
		t.Fatal("invalid project state")
	}
	p.Name = "new"
	tunnelPost(t, app, cookie, csrf, "save-project", p, 200)
	copy := p
	copy.ID = ""
	copy.Name = "copy"
	v = tunnelPost(t, app, cookie, csrf, "save-project", copy, 200)
	if len(v.Projects) != 2 {
		t.Fatal("missing draft")
	}
	tunnelPost(t, app, cookie, csrf, "delete-project", map[string]string{"id": v.Projects[1].ID}, 200)
	if b, _ := os.ReadFile(legacy); !bytes.Equal(b, before) {
		t.Fatal("legacy config changed")
	}
	encrypted, err := os.ReadFile(filepath.Join(dir, "store.enc"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encrypted, []byte(token)) || bytes.Contains(encrypted, []byte(draftTarget)) {
		t.Fatal("plaintext in store")
	}
	key, err := os.ReadFile(filepath.Join(dir, "store.key"))
	if err != nil {
		t.Fatal(err)
	}
	oldKey, err := os.ReadFile(filepath.Join(app.store.directory, "secret.key"))
	if err != nil || bytes.Equal(oldKey, key) {
		t.Fatal("key separation failed")
	}
	for _, n := range []string{"store.enc", "store.key"} {
		info, err := os.Stat(filepath.Join(dir, n))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("private mode", err)
		}
	}
	cfg, err := loadTunnelConfig(dir)
	if err != nil || len(cfg.Projects) != 1 || cfg.Token != token {
		t.Fatal("tunnel store reload failed", err)
	}
	cipher, err := tunnelCipher(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cipher.Open(nil, encrypted[:cipher.NonceSize()], encrypted[cipher.NonceSize():], []byte("opernwrtdocker-v1")); err == nil {
		t.Fatal("AAD not independent")
	}
	r := requestAPI(app, "GET", tunnelTestBase, "", cookie, "")
	if strings.Contains(r.Body.String(), token) || strings.Contains(r.Body.String(), `"token":`) {
		t.Fatal("token exposed")
	}
	f.mu.Lock()
	f.unavailable = true
	f.mu.Unlock()
	r = requestAPI(app, "GET", tunnelTestBase, "", cookie, "")
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"state":"unknown"`) || !strings.Contains(r.Body.String(), `"runnerAvailable":false`) {
		t.Fatal(r.Code, r.Body.String())
	}
	tunnelPost(t, app, cookie, csrf, "save-project", p, 409)
	tunnelPost(t, app, cookie, csrf, "delete-project", map[string]string{"id": p.ID}, 409)
	tunnelPost(t, app, cookie, csrf, "disable", struct{}{}, 503)
}

// TestDevTunnelSharedDomain verifies that only opening a tunnel reserves its domain.
func TestDevTunnelSharedDomain(t *testing.T) {
	app, f, cookie, csrf := tunnelTestApp(t)
	tunnelPost(t, app, cookie, csrf, "save-server", map[string]string{"server": "8.8.8.8:7000", "token": "test-fixture"}, 200)
	tunnelPost(t, app, cookie, csrf, "cert-generate", struct{}{}, 200)
	web := tunnelProject{Name: "Web", Domain: "shared.example", Target: draftTarget, DurationMinutes: 30}
	v := tunnelPost(t, app, cookie, csrf, "save-project", web, 200)
	webID := map[string]string{"id": v.Projects[0].ID}
	model := tunnelProject{Name: "Model", Domain: "SHARED.example", Target: "192.168.50.77:11434", DurationMinutes: 10}
	f.mu.Lock()
	f.s.Targets = append(f.s.Targets, model.Target)
	f.mu.Unlock()
	v = tunnelPost(t, app, cookie, csrf, "save-project", model, 200)
	if len(v.Projects) != 2 || v.Projects[0].ID == v.Projects[1].ID || v.Projects[0].State != "closed" || v.Projects[1].State != "closed" {
		t.Fatal("shared-domain drafts should be independent and closed")
	}
	model.ID = v.Projects[1].ID
	modelID := map[string]string{"id": model.ID}
	tunnelPost(t, app, cookie, csrf, "open", confirmedOpen(v.Projects[0]), 200)
	model.Name = "Qwen"
	tunnelPost(t, app, cookie, csrf, "save-project", model, 200)
	v = tunnelPost(t, app, cookie, csrf, "probe", modelID, 200)
	if v.Projects[0].State != "open" || v.Projects[1].State != "closed" || v.Projects[1].Name != model.Name {
		t.Fatal("saving or probing the second project changed the live mapping")
	}
	body, err := json.Marshal(confirmedOpen(v.Projects[1]))
	if err != nil {
		t.Fatal(err)
	}
	res := requestAPI(app, "POST", tunnelTestBase+"/open", string(body), cookie, csrf)
	if res.Code != 409 || !strings.Contains(res.Body.String(), web.Name) || strings.Contains(res.Body.String(), web.Domain) {
		t.Fatal("expected a conflict naming the active project without exposing the domain")
	}
	tunnelPost(t, app, cookie, csrf, "close", webID, 200)
	v = tunnelPost(t, app, cookie, csrf, "open", confirmedOpen(v.Projects[1]), 200)
	if v.Projects[0].State != "closed" || v.Projects[1].State != "open" {
		t.Fatal("domain not released after closing the first project")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var targets []string
	for _, q := range f.calls {
		if q.Action == "open" {
			if q.Domain != web.Domain {
				t.Fatal("runner did not receive the normalized shared domain")
			}
			targets = append(targets, q.Target)
		}
	}
	if !slices.Equal(targets, []string{web.Target, model.Target}) {
		t.Fatal("unexpected runner opens", targets)
	}
}

func TestDevTunnelManualLANTarget(t *testing.T) {
	app, f, cookie, csrf := tunnelTestApp(t)
	tunnelPost(t, app, cookie, csrf, "save-server", map[string]string{"server": "8.8.8.8:7000", "token": "test-fixture"}, 200)
	tunnelPost(t, app, cookie, csrf, "cert-generate", struct{}{}, 200)
	p := tunnelProject{Name: "Model", Domain: "model.example", Target: "192.168.50.77:11434", DurationMinutes: 10}
	v := tunnelPost(t, app, cookie, csrf, "save-project", p, 200)
	id := map[string]string{"id": v.Projects[0].ID}
	if v.Projects[0].TargetAllowed || v.TargetLAN != "" {
		t.Fatal("legacy policy silently expanded")
	}
	tunnelPost(t, app, cookie, csrf, "probe", id, 403)
	f.mu.Lock()
	f.s.TargetLAN = "192.168.50.0/24"
	f.s.ExcludeHosts = []string{"192.168.50.1", "192.168.50.10"}
	f.mu.Unlock()
	v = tunnelPost(t, app, cookie, csrf, "probe", id, 200)
	if !v.Projects[0].TargetAllowed || v.TargetLAN != "192.168.50.0/24" || slices.Contains(v.Targets, p.Target) {
		t.Fatal("manual authorization must be independent of presets")
	}
	v = tunnelPost(t, app, cookie, csrf, "open", confirmedOpen(v.Projects[0]), 200)
	if v.Projects[0].State != "open" {
		t.Fatal("manual endpoint did not open")
	}
	tunnelPost(t, app, cookie, csrf, "close", id, 200)
	f.mu.Lock()
	f.s.ExcludeHosts = append(f.s.ExcludeHosts, "192.168.50.77")
	f.mu.Unlock()
	tunnelPost(t, app, cookie, csrf, "open", confirmedOpen(v.Projects[0]), 403)
}

func TestDevTunnelRunnerActionsAndRecovery(t *testing.T) {
	app, f, cookie, csrf := tunnelTestApp(t)
	none := struct{}{}
	v := tunnelPost(t, app, cookie, csrf, "save-server", map[string]string{"server": "8.8.8.8:7000", "token": "test-fixture"}, 200)
	if v.Server != "8.***.***.8:7000" || strings.Contains(fmt.Sprint(v), "8.8.8.8:7000") {
		t.Fatalf("server not redacted: %#v", v.Server)
	}
	tunnelPost(t, app, cookie, csrf, "cert-generate", none, 200)
	p := tunnelProject{Name: "web", Target: "192.168.50.3:8080", Domain: "project.example", DurationMinutes: 30}
	v = tunnelPost(t, app, cookie, csrf, "save-project", p, 200)
	if v.Projects[0].Domain != "pr****t.example" || strings.Contains(fmt.Sprint(v.Projects[0]), "project.example") {
		t.Fatalf("domain not redacted: %#v", v.Projects[0].Domain)
	}
	p.ID = v.Projects[0].ID
	id := map[string]string{"id": p.ID}
	tunnelPost(t, app, cookie, csrf, "open", confirmedOpen(v.Projects[0]), 403)
	tunnelPost(t, app, cookie, csrf, "enable", none, 200)
	tunnelPost(t, app, cookie, csrf, "probe", id, 403)
	tunnelPost(t, app, cookie, csrf, "open", confirmedOpen(v.Projects[0]), 403)
	// Empty domain on update must keep the stored plaintext domain for later opens.
	keep := tunnelProject{ID: p.ID, Name: "web", Target: draftTarget, Domain: "", DurationMinutes: 30}
	v = tunnelPost(t, app, cookie, csrf, "save-project", keep, 200)
	if v.Projects[0].Domain != "pr****t.example" {
		t.Fatal("empty domain cleared stored domain")
	}
	p.Target = draftTarget
	p.Domain = "project.example"
	tunnelPost(t, app, cookie, csrf, "probe", id, 200)
	v = tunnelPost(t, app, cookie, csrf, "open", confirmedOpen(v.Projects[0]), 200)
	if v.Projects[0].ExpiresAt <= time.Now().Unix() || v.Projects[0].State != "open" {
		t.Fatal("missing open acknowledgement")
	}
	tunnelPost(t, app, cookie, csrf, "save-project", p, 409)
	tunnelPost(t, app, cookie, csrf, "delete-project", id, 409)
	tunnelPost(t, app, cookie, csrf, "save-server", map[string]string{"server": "other.example:7000"}, 409)
	tunnelPost(t, app, cookie, csrf, "close", id, 200)
	tunnelPost(t, app, cookie, csrf, "open", confirmedOpen(v.Projects[0]), 200)
	f.mu.Lock()
	f.holdDisable = true
	f.mu.Unlock()
	tunnelPost(t, app, cookie, csrf, "disable", none, 503)
	f.mu.Lock()
	f.holdDisable = false
	f.mu.Unlock()
	v = tunnelPost(t, app, cookie, csrf, "disable", none, 200)
	if v.Enabled || v.Projects[0].State != "closed" {
		t.Fatal("did not confirm global shutdown")
	}
	f.mu.Lock()
	f.unavailable = true
	f.mu.Unlock()
	tunnelPost(t, app, cookie, csrf, "open", confirmedOpen(v.Projects[0]), 503)
	f.mu.Lock()
	f.unavailable = false
	f.mu.Unlock()
	r := requestAPI(app, "GET", tunnelTestBase, "", cookie, "")
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"enabled":false`) {
		t.Fatal("recovery did not leave runner disabled")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[string]bool{}
	var rev int64
	counts := map[string]int{}
	boots := map[string]bool{}
	for _, q := range f.calls {
		if q.Revision <= rev || q.RequestID == "" || seen[q.RequestID] || q.Boot == "" {
			t.Fatal("non-monotonic or duplicate runner request")
		}
		seen[q.RequestID] = true
		rev = q.Revision
		counts[q.Action]++
		if q.Action == "reset" {
			if boots[q.Boot] {
				t.Fatal("reused reset epoch")
			}
			boots[q.Boot] = true
		}
		if q.Action == "probe" && (q.ProjectID != p.ID || q.Target != draftTarget || q.Server != "" || q.Domain != "" || q.DurationSeconds != 0) {
			t.Fatal("probe must carry only the approved target and project ID")
		}
		if q.Action == "open" {
			if q.Target != draftTarget || q.ProjectID != p.ID || q.Server != "8.8.8.8:7000" || q.Domain != p.Domain || q.DurationSeconds != 1800 || q.Token != "test-fixture" || !strings.Contains(q.CAPem, "BEGIN CERTIFICATE") {
				t.Fatal("incomplete or unapproved runner request")
			}
		} else if q.Token != "" || q.CAPem != "" {
			t.Fatal("credentials attached to unrelated action")
		}
	}
	if counts["open"] != 2 || counts["probe"] != 1 || counts["enable"] != 1 || counts["reset"] != 2 {
		t.Fatal(counts)
	}
}

// TestDevTunnelCustomMinutes checks the stored minutes and the runner's wire unit.
func TestDevTunnelCustomMinutes(t *testing.T) {
	app, f, cookie, csrf := tunnelTestApp(t)
	tunnelPost(t, app, cookie, csrf, "save-server", map[string]string{"server": "192.168.50.1:7000", "token": "test-fixture"}, 200)
	tunnelPost(t, app, cookie, csrf, "cert-generate", struct{}{}, 200)
	p := tunnelProject{Name: "week", Target: draftTarget, Domain: "week.example", DurationMinutes: 7 * 24 * 60}
	v := tunnelPost(t, app, cookie, csrf, "save-project", p, 200)
	v = tunnelPost(t, app, cookie, csrf, "open", confirmedOpen(v.Projects[0]), 200)
	if v.Projects[0].DurationMinutes != p.DurationMinutes || v.Projects[0].State != "open" {
		t.Fatal("multi-day duration was not preserved on open")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, q := range f.calls {
		if q.Action == "open" && q.DurationSeconds == 7*24*60*60 {
			return
		}
	}
	t.Fatal("runner did not receive the full seven-day duration")
}

// A draft with a target alone can probe, but cannot enable or open. Verify nothing else reaches the runner.
func TestDevTunnelDisabledDraftProbe(t *testing.T) {
	app, f, cookie, csrf := tunnelTestApp(t)
	none := struct{}{}
	tunnelPost(t, app, cookie, csrf, "enable", none, 409)
	tunnelPost(t, app, cookie, csrf, "save-server", map[string]string{"server": "relay.example:7000"}, 400)
	p := tunnelProject{Name: "target only", Target: draftTarget, DurationMinutes: 1440}
	v := tunnelPost(t, app, cookie, csrf, "save-project", p, 200)
	id := map[string]string{"id": v.Projects[0].ID}
	v = tunnelPost(t, app, cookie, csrf, "probe", id, 200)
	if v.Enabled || v.Server != "" || v.TokenSet || v.CertExpiresAt != "" || v.Projects[0].Domain != "" || v.Projects[0].State != "closed" {
		t.Fatal("probe mutated the draft or required a relay")
	}
	tunnelPost(t, app, cookie, csrf, "open", confirmedOpen(v.Projects[0]), 409)
	f.mu.Lock()
	f.s.Isolated = false
	f.mu.Unlock()
	tunnelPost(t, app, cookie, csrf, "probe", id, 403)
	f.mu.Lock()
	f.s.Isolated = true
	f.s.Targets = nil
	f.mu.Unlock()
	tunnelPost(t, app, cookie, csrf, "probe", id, 403)
	p.ID = id["id"]
	p.DurationMinutes = 1441
	v = tunnelPost(t, app, cookie, csrf, "save-project", p, 200)
	if v.Projects[0].DurationMinutes != p.DurationMinutes {
		t.Fatal("editing a draft truncated the requested duration")
	}
	for _, minutes := range []int{0, -1, 1 << 30} {
		p.DurationMinutes = minutes
		tunnelPost(t, app, cookie, csrf, "save-project", p, 400)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	probes := 0
	for _, q := range f.calls {
		switch q.Action {
		case "enable", "open":
			t.Fatalf("unexpected %s", q.Action)
		case "probe":
			probes++
			if q.Target != draftTarget || q.ProjectID != id["id"] || q.Server != "" || q.Token != "" || q.CAPem != "" || q.Domain != "" || q.DurationSeconds != 0 {
				t.Fatal("probe included relay or unrelated data")
			}
		}
	}
	if probes != 1 {
		t.Fatal("unauthorized probe dispatched", probes)
	}
}

func TestDevTunnelValidationAndExport(t *testing.T) {
	for _, addr := range []string{"8.8.8.8:0", "01.2.3.4:10", "a..b:123", "x:065", "udp://x:80", "x:65536", "a.com/path:123", "[fe80::1%lo0]:80"} {
		if tunnelEndpoint(addr) {
			t.Fatal("invalid endpoint accepted", addr)
		}
	}
	for _, domain := range []string{"*.host.test", "127.0.0.1", "test", "-app.test", "host.test.", "http://host.test", "a.test:42"} {
		if tunnelDomain(domain) {
			t.Fatal("invalid domain accepted", domain)
		}
	}
	if tunnelEndpoint("localhost:8080") {
		t.Fatal("DNS accepted as target")
	}
	app, _, cookie, csrf := tunnelTestApp(t)
	tunnelPost(t, app, cookie, csrf, "cert-generate", struct{}{}, 200)
	tunnelPost(t, app, cookie, csrf, "cert-export", map[string]bool{"confirm": true}, 403)
	for _, fixture := range []struct {
		url, remote      string
		confirm, forward bool
		code             int
	}{{"https://relay.test", "192.0.2.1:1234", true, false, 200}, {"https://relay.test", "127.0.0.1:42", false, false, 403}, {"http://localhost", "127.0.0.1:42", true, false, 200}, {"http://relay.test", "127.0.0.1:42", true, false, 403}, {"http://localhost", "127.0.0.1:42", true, true, 403}} {
		body := "{\"confirm\":false}"
		if fixture.confirm {
			body = "{\"confirm\":true}"
		}
		r := httptest.NewRequest("POST", fixture.url+tunnelTestBase+"/cert-export", strings.NewReader(body))
		r.AddCookie(cookie)
		r.RemoteAddr = fixture.remote
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-CSRF-Token", csrf)
		if fixture.forward {
			r.Header.Set("X-Forwarded-Proto", "https")
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		if w.Code != fixture.code {
			t.Fatal("unexpected export result", fixture.code, w.Code)
		}
		if w.Code == 200 {
			var bundle map[string]string
			if json.Unmarshal(w.Body.Bytes(), &bundle) != nil || len(bundle) != 3 || bundle["serverCert"] == "" || bundle["serverKey"] == "" || bundle["caCert"] == "" || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("invalid export contract")
			}
		}
	}
}

func TestDevTunnelPerProjectServer(t *testing.T) {
	app, f, cookie, csrf := tunnelTestApp(t)
	legacy := tunnelPost(t, app, cookie, csrf, "save-server", map[string]string{"server": "8.8.8.8:7000", "token": "test-fixture"}, 200)
	if len(legacy.Servers) != 1 || legacy.Servers[0].ID != "legacy" || legacy.Servers[0].Server != "8.***.***.8:7000" {
		t.Fatalf("legacy save did not become a named relay: %#v", legacy.Servers)
	}
	v := tunnelPost(t, app, cookie, csrf, "save-server", map[string]any{
		"servers": []map[string]string{
			{"id": "legacy", "name": "国内", "server": ""},
			{"name": "国外", "server": "1.1.1.1:17001"},
		},
	}, 200)
	if len(v.Servers) != 2 || v.Servers[1].Name != "国外" || v.Servers[1].Server != "1.***.***.1:17001" {
		t.Fatalf("server list not saved: %#v", v.Servers)
	}
	if strings.Contains(fmt.Sprint(v), "1.1.1.1:17001") || strings.Contains(fmt.Sprint(v), "8.8.8.8:7000") {
		t.Fatal("plaintext relay leaked")
	}
	tunnelPost(t, app, cookie, csrf, "cert-generate", struct{}{}, 200)
	home := tunnelPost(t, app, cookie, csrf, "save-project", tunnelProject{Name: "home", Domain: "home.example", Target: draftTarget, DurationMinutes: 10, ServerID: v.Servers[0].ID}, 200)
	away := tunnelPost(t, app, cookie, csrf, "save-project", tunnelProject{Name: "away", Domain: "away.example", Target: draftTarget, DurationMinutes: 10, ServerID: v.Servers[1].ID}, 200)
	if home.Projects[0].ServerID != v.Servers[0].ID || away.Projects[1].ServerID != v.Servers[1].ID {
		t.Fatal("project server assignment missing")
	}
	tunnelPost(t, app, cookie, csrf, "open", confirmedOpen(home.Projects[0]), 200)
	both := tunnelPost(t, app, cookie, csrf, "open", confirmedOpen(away.Projects[1]), 200)
	if both.Projects[0].State != "open" || both.Projects[1].State != "open" {
		t.Fatal("both relays should be active")
	}
	remaining := tunnelPost(t, app, cookie, csrf, "close", map[string]string{"id": home.Projects[0].ID}, 200)
	if remaining.Projects[0].State != "closed" || remaining.Projects[1].State != "open" {
		t.Fatal("closing one relay affected the other")
	}
	f.mu.Lock()
	var opened []string
	var authorities []string
	for _, q := range f.calls {
		if q.Action == "open" {
			opened = append(opened, q.Server)
			if q.Token == "test-fixture" {
				authorities = append(authorities, q.CAPem)
			}
		}
	}
	f.mu.Unlock()
	if len(authorities) != 2 || authorities[0] == "" || authorities[0] != authorities[1] {
		t.Fatal("the two relays must share the configured token and authority")
	}
	if !slices.Equal(opened, []string{"8.8.8.8:7000", "1.1.1.1:17001"}) {
		t.Fatal("open did not use the project relay", opened)
	}
	tunnelPost(t, app, cookie, csrf, "close", map[string]string{"id": away.Projects[1].ID}, 200)
	tunnelPost(t, app, cookie, csrf, "save-server", map[string]any{
		"servers": []map[string]string{{"id": v.Servers[0].ID, "name": "国内", "server": ""}},
	}, 409)
	tunnelPost(t, app, cookie, csrf, "save-project", tunnelProject{Name: "bad", Target: draftTarget, DurationMinutes: 5, ServerID: "missing"}, 400)
}

// TestDevTunnelClearLastServer exercises migration on read and durable deletion
// on save. A stored token alone must not bring back a previously deleted relay.
func TestDevTunnelClearLastServer(t *testing.T) {
	app, _, cookie, csrf := tunnelTestApp(t)
	dir := app.devTunnels.dir
	legacy := tunnelConfig{Server: "192.0.2.10:17001", Token: "fixture-token"}
	if err := saveTunnelConfig(dir, legacy); err != nil {
		t.Fatal(err)
	}
	read := func() tunnelView {
		t.Helper()
		r := requestAPI(app, "GET", tunnelTestBase, "", cookie, "")
		var view tunnelView
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &view) != nil {
			t.Fatal("cannot read tunnel status")
		}
		return view
	}
	if v := read(); len(v.Servers) != 1 || v.Servers[0].ID != tunnelLegacyServerID {
		t.Fatal("missing legacy relay")
	}
	if cfg, err := loadTunnelConfig(dir); err != nil || cfg.Servers != nil || cfg.Server != legacy.Server {
		t.Fatal("reading a legacy configuration modified it")
	}
	clearLast := func() {
		t.Helper()
		v := tunnelPost(t, app, cookie, csrf, "save-server", map[string]any{"servers": []tunnelServer{}}, 200)
		for _, view := range []tunnelView{v, read()} {
			if view.ServerSet || view.Server != "" || view.Servers == nil || len(view.Servers) != 0 || !view.TokenSet {
				t.Fatal("empty server list was not preserved across reload")
			}
		}
		if cfg, err := loadTunnelConfig(dir); err != nil || cfg.Server != "" || len(cfg.Servers) != 0 || cfg.Token != legacy.Token {
			t.Fatal("unexpected persisted server or token after deletion")
		}
	}
	clearLast()
	tunnelPost(t, app, cookie, csrf, "save-server", map[string]any{
		"servers": []tunnelServer{{Name: "A", Server: "192.0.2.11:17001"}},
	}, 200)
	clearLast()
}

// TestDevTunnelLegacyServerGuard ensures legacy writes cannot retarget a
// multi-server project or partially replace the shared token on rejection.
func TestDevTunnelLegacyServerGuard(t *testing.T) {
	app, _, cookie, csrf := tunnelTestApp(t)
	const first, second = "192.0.2.10:17001", "192.0.2.11:17001"
	legacy := tunnelConfig{Server: first, Token: "original", Projects: []tunnelProject{
		{ID: "old", Name: "A", Target: draftTarget, DurationMinutes: 10},
	}}
	if err := saveTunnelConfig(app.devTunnels.dir, legacy); err != nil {
		t.Fatal(err)
	}
	v := tunnelPost(t, app, cookie, csrf, "save-server", map[string]any{
		"servers": []tunnelServer{{Name: "B", Server: second}, {ID: tunnelLegacyServerID, Name: "A"}},
	}, 200)
	if v.Projects[0].ServerID != v.Servers[1].ID || v.Projects[0].ServerID != tunnelLegacyServerID {
		t.Fatal("reordering servers changed a migrated project's binding")
	}
	for _, address := range []string{first, "192.0.2.12:17001"} {
		tunnelPost(t, app, cookie, csrf, "save-server", map[string]string{"server": address, "token": "rejected"}, 409)
	}
	tunnelPost(t, app, cookie, csrf, "save-server", map[string]any{"server": first, "servers": []tunnelServer{}}, 400)
	tunnelPost(t, app, cookie, csrf, "save-server", map[string]any{
		"servers": []tunnelServer{{ID: v.Servers[0].ID, Name: "B", Server: first}, {ID: tunnelLegacyServerID, Name: "A"}},
	}, 400)
	cfg, err := loadTunnelConfig(app.devTunnels.dir)
	if err != nil || len(cfg.Servers) != 2 || cfg.Servers[0].Server != second || cfg.Servers[1].Server != first || cfg.Token != legacy.Token {
		t.Fatal("rejected server update changed stored credentials or endpoints")
	}
	tunnelPost(t, app, cookie, csrf, "save-server", map[string]string{"server": "", "token": "rotated"}, 200)
	v = tunnelPost(t, app, cookie, csrf, "save-server", map[string]any{
		"servers": []tunnelServer{{ID: tunnelLegacyServerID, Name: "A"}},
	}, 200)
	if len(v.Servers) != 1 || v.Projects[0].ServerID != v.Servers[0].ID {
		t.Fatal("removing an unused relay changed the project binding")
	}
	tunnelPost(t, app, cookie, csrf, "save-server", map[string]string{"server": second}, 200)
	cfg, err = loadTunnelConfig(app.devTunnels.dir)
	if err != nil || cfg.Token != "rotated" || cfg.Server != second || cfg.Servers[0].Server != second {
		t.Fatal("token-only or legacy single-server update failed")
	}
}

// TestDevTunnelStaleOpen simulates a second tab editing a confirmed mapping
// before the first tab submits. Old confirmations must never launch frpc.
func TestDevTunnelStaleOpen(t *testing.T) {
	app, f, cookie, csrf := tunnelTestApp(t)
	post := func(action string, body any, want int) tunnelView {
		t.Helper()
		return tunnelPost(t, app, cookie, csrf, action, body, want)
	}
	servers := []tunnelServer{{Name: "A", Server: "192.0.2.10:17001"}, {Name: "B", Server: "192.0.2.11:17001"}}
	v := post("save-server", map[string]any{"servers": servers, "token": "fixture-token"}, 200)
	servers[0].ID, servers[1].ID = v.Servers[0].ID, v.Servers[1].ID
	post("cert-generate", struct{}{}, 200)
	p := tunnelProject{Name: "web", Domain: "docs.example", DurationMinutes: 10, Target: draftTarget, ServerID: servers[0].ID}
	v = post("save-project", p, 200)
	p.ID = v.Projects[0].ID
	post("open", map[string]string{"id": p.ID}, 409)
	post("open", map[string]string{"id": p.ID, "openRevision": "invalid"}, 409)
	post("probe", confirmedOpen(v.Projects[0]), 400)
	change := func(action string, input any) {
		t.Helper()
		before := confirmedOpen(v.Projects[0])
		v = post(action, input, 200)
		if len(v.Projects[0].OpenRevision) != 64 || v.Projects[0].OpenRevision == before["openRevision"] {
			t.Fatal("configuration change did not invalidate confirmation", action)
		}
		post("open", before, 409)
	}
	p.ServerID = servers[1].ID
	change("save-project", p)
	masked := v.Servers[1].Server
	servers[1].Server = "192.1.2.11:17001"
	change("save-server", map[string]any{"servers": servers})
	if v.Servers[1].Server != masked {
		t.Fatal("fixture requires indistinguishable redacted endpoints")
	}
	p.ServerID = "" // An old edit client omits the binding; preserve B.
	p.Domain = "dogs.example"
	change("save-project", p)
	p.DurationMinutes++
	change("save-project", p)
	change("save-server", map[string]string{"token": "new-token"})
	change("cert-generate", struct{}{})
	post("open", confirmedOpen(v.Projects[0]), 200)
	f.mu.Lock()
	defer f.mu.Unlock()
	opens := 0
	for _, q := range f.calls {
		if q.Action == "open" {
			opens++
			if q.Server != servers[1].Server || q.Domain != p.Domain || q.Token != "new-token" || q.DurationSeconds != 660 {
				t.Fatal("opened a different configuration from the one confirmed")
			}
		}
	}
	if opens != 1 {
		t.Fatal("unexpected number of opens", opens)
	}
}

func TestDevTunnelHeartbeatWithoutBrowser(t *testing.T) {
	f := new(fakeTunnelIPC)
	m := newTunnelManager(t.TempDir(), f.invoke, 15*time.Millisecond)
	defer m.close()
	deadline := time.After(time.Second)
	for {
		f.mu.Lock()
		actions := []string{}
		for _, q := range f.calls {
			actions = append(actions, q.Action)
		}
		f.mu.Unlock()
		if len(actions) >= 4 {
			if !slices.Equal(actions[:4], []string{"reset", "heartbeat", "heartbeat", "heartbeat"}) {
				t.Fatal(actions)
			}
			return
		}
		select {
		case <-deadline:
			t.Fatal("no independent heartbeat")
		case <-time.After(time.Millisecond):
		}
	}
}
