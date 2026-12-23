package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"opernwrtdocker/backend/internal/devtunnel"
)

type tunnelViewProject struct {
	tunnelProject
	devtunnel.ProjectStatus
	TargetAllowed bool   `json:"targetAllowed"`
	OpenRevision  string `json:"openRevision"`
}
type tunnelViewServer struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Server string `json:"server"`
}
type tunnelView struct {
	Server          string              `json:"server"`
	ServerSet       bool                `json:"serverSet"`
	Servers         []tunnelViewServer  `json:"servers"`
	TokenSet        bool                `json:"tokenSet"`
	Enabled         bool                `json:"enabled"`
	RunnerAvailable bool                `json:"runnerAvailable"`
	Isolated        bool                `json:"isolated"`
	Targets         []string            `json:"targets"`
	TargetLAN       string              `json:"targetLan,omitempty"`
	Projects        []tunnelViewProject `json:"projects"`
	CertExpiresAt   string              `json:"certExpiresAt"`
}

// projectState treats absence from a confirmed complete runner snapshot as closed, never an IPC failure.
func projectState(s devtunnel.Status, available bool, id string) devtunnel.ProjectStatus {
	if !available {
		return devtunnel.ProjectStatus{State: "unknown"}
	}
	p, ok := s.Projects[id]
	if !ok {
		return devtunnel.ProjectStatus{State: "closed"}
	}
	switch p.State {
	case "closed", "expired", "opening", "open", "closing", "error":
		return p
	}
	return devtunnel.ProjectStatus{State: "unknown"}
}
func closedProject(s devtunnel.Status, available bool, id string) bool {
	p := projectState(s, available, id)
	return p.State == "closed" || p.State == "expired"
}
func allTunnelProjectsClosed(s devtunnel.Status) bool {
	for id := range s.Projects {
		if !closedProject(s, true, id) {
			return false
		}
	}
	return true
}

// certDir validates ancestors before passing the dedicated certificate directory to the cert module.
func (m *tunnelManager) certDir(create bool) (string, error) {
	dir := filepath.Join(m.dir, "certs")
	if err := tunnelPrivateDir(m.dir, create); err != nil {
		return "", err
	}
	return dir, tunnelPrivateDir(dir, create)
}

// redactTunnelLabel masks the middle of one DNS label; short labels become all '*'.
func redactTunnelLabel(label string) string {
	n := len(label)
	switch {
	case n == 0:
		return ""
	case n <= 2:
		return strings.Repeat("*", n)
	case n <= 4:
		return label[:1] + strings.Repeat("*", n-2) + label[n-1:]
	default:
		return label[:2] + strings.Repeat("*", n-3) + label[n-1:]
	}
}

// redactTunnelDomain returns a display-only domain; the final label (TLD) stays readable.
func redactTunnelDomain(domain string) string {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if domain == "" {
		return ""
	}
	parts := strings.Split(domain, ".")
	for i := range parts {
		if i == len(parts)-1 && len(parts) >= 2 {
			continue
		}
		parts[i] = redactTunnelLabel(parts[i])
	}
	return strings.Join(parts, ".")
}

// redactTunnelServer keeps the port and first/last IPv4 octets; never returns a usable endpoint.
func redactTunnelServer(server string) string {
	server = strings.TrimSpace(server)
	if server == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(server)
	if err != nil {
		return "***"
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Is4() {
		return "***:" + port
	}
	octets := strings.Split(ip.String(), ".")
	return fmt.Sprintf("%s.***.***.%s:%s", octets[0], octets[3], port)
}

// writeView exposes only fields in the public contract, even if the runner protocol grows.
// Domains and the frps endpoint are redacted here; plaintext never leaves the encrypted store via this API.
func (m *tunnelManager) writeView(w http.ResponseWriter, c tunnelConfig, s devtunnel.Status, available bool) {
	v := tunnelView{
		Server: redactTunnelServer(c.Server), ServerSet: len(c.Servers) > 0, TokenSet: c.Token != "",
		Servers: []tunnelViewServer{}, RunnerAvailable: available, Projects: []tunnelViewProject{}, Targets: []string{},
	}
	for _, item := range c.Servers {
		v.Servers = append(v.Servers, tunnelViewServer{ID: item.ID, Name: item.Name, Server: redactTunnelServer(item.Server)})
	}
	if available {
		v.Enabled = s.Enabled
		v.Isolated = s.Isolated
		v.Targets = append(v.Targets, s.Targets...)
		if s.Isolated {
			v.TargetLAN = s.TargetLAN
		}
	}
	var ca string
	dir, err := m.certDir(false)
	if err == nil {
		v.CertExpiresAt, ca, err = tunnelCertStatus(dir)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		apiError(w, 500, "unable to read tunnel certificate status")
		return
	}
	for _, p := range c.Projects {
		relay, _ := tunnelProjectServer(c, p)
		revision, err := tunnelOpenRevision(p, relay, c.Token, ca)
		if err != nil {
			apiError(w, 500, "unable to prepare tunnel confirmation")
			return
		}
		shown := p
		shown.Domain = redactTunnelDomain(p.Domain)
		v.Projects = append(v.Projects, tunnelViewProject{
			tunnelProject: shown, ProjectStatus: projectState(s, available, p.ID),
			TargetAllowed: available && s.PermitsTarget(p.Target), OpenRevision: revision,
		})
	}
	writeJSON(w, 200, v)
}

type tunnelProjectRef struct {
	ID string `json:"id"`
}

type tunnelOperation struct {
	tunnelProjectRef
	OpenRevision string `json:"openRevision"`
}

type tunnelInput struct {
	project tunnelProject
	server  struct {
		Server  string          `json:"server"`
		Token   string          `json:"token"`
		Servers *[]tunnelServer `json:"servers"`
	}
	op     tunnelOperation
	export struct {
		Confirm bool `json:"confirm"`
	}
}

// decodeTunnelAction binds each action to its own strict JSON schema before acquiring the mutation gate.
func decodeTunnelAction(w http.ResponseWriter, r *http.Request, action string) (tunnelInput, bool) {
	var in tunnelInput
	var dst any
	switch action {
	case "save-project":
		dst = &in.project
	case "save-server":
		dst = &in.server
	case "open":
		dst = &in.op
	case "probe", "close", "delete-project":
		dst = &in.op.tunnelProjectRef
	case "cert-generate", "enable", "disable":
		dst = &struct{}{}
	case "cert-export":
		dst = &in.export
	default:
		apiError(w, 404, "unknown tunnel action")
		return in, false
	}
	ok := decodeJSON(w, r, dst)
	return in, ok
}

// handleDevTunnels runs after the router's same-origin, session and CSRF checks.
func (app *App) handleDevTunnels(w http.ResponseWriter, r *http.Request) {
	const base = "/api/dev-tunnels"
	action := strings.TrimPrefix(r.URL.Path, base+"/")
	root := r.URL.Path == base
	if root && r.Method != "GET" || !root && r.Method != "POST" {
		if root {
			w.Header().Set("Allow", "GET")
		} else {
			w.Header().Set("Allow", "POST")
		}
		apiError(w, 405, "method not allowed")
		return
	}
	var in tunnelInput
	var ok bool
	if !root {
		in, ok = decodeTunnelAction(w, r, action)
		if !ok {
			return
		}
	}
	if action == "cert-export" && (!in.export.Confirm || !safeTunnelExport(r)) {
		apiError(w, 403, "confirmed export requires TLS or a direct loopback connection")
		return
	}
	m := app.devTunnels
	if m == nil {
		apiError(w, 503, "tunnel controller unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 14*time.Second)
	defer cancel()
	if err := m.lock(ctx); err != nil {
		apiError(w, 503, "tunnel controller busy")
		return
	}
	defer m.unlock()
	c, err := loadTunnelConfig(m.dir)
	if err != nil {
		apiError(w, 500, "unable to read tunnel configuration")
		return
	}
	normalizeTunnelConfig(&c)
	if action == "cert-export" {
		m.export(w)
		return
	}
	s, err := m.session(ctx)
	available := err == nil
	if root {
		m.writeView(w, c, s, available)
		return
	}
	switch action {
	case "save-server", "save-project", "delete-project":
		m.edit(w, action, in, c, s, available)
	case "cert-generate":
		m.generate(w, c, s, available)
	default:
		m.operate(ctx, w, action, in.op, c, s, available)
	}
}

// safeTunnelExport allows direct TLS, or both a local peer and a loopback Host (e.g. SSH forwarding).
// Forwarding headers can disqualify HTTP but can never establish trusted transport.
func safeTunnelExport(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	peer, _, e := net.SplitHostPort(r.RemoteAddr)
	a, e2 := netip.ParseAddr(peer)
	if e != nil || e2 != nil || !a.IsLoopback() {
		return false
	}
	for k := range r.Header {
		if strings.EqualFold(k, "Forwarded") || strings.HasPrefix(strings.ToLower(k), "x-forwarded-") || strings.EqualFold(k, "X-Real-IP") {
			return false
		}
	}
	host := r.Host
	if h, _, e := net.SplitHostPort(host); e == nil {
		host = h
	}
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return strings.EqualFold(host, "localhost") || err == nil && ip.IsLoopback()
}

// export whitelists only server materials; the signing key is never returned.
func (m *tunnelManager) export(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	dir, err := m.certDir(false)
	if err != nil {
		apiError(w, 409, "tunnel certificates unavailable")
		return
	}
	keys, err := tunnelExportCerts(dir)
	if err != nil || keys["serverCert"] == "" || keys["serverKey"] == "" || keys["caCert"] == "" {
		apiError(w, 409, "tunnel certificates unavailable")
		return
	}
	writeJSON(w, 200, map[string]string{"serverCert": keys["serverCert"], "serverKey": keys["serverKey"], "caCert": keys["caCert"]})
}

// generate does not rotate keys while a runner is active or its existing projects are unconfirmed.
func (m *tunnelManager) generate(w http.ResponseWriter, c tunnelConfig, s devtunnel.Status, available bool) {
	if !available && len(c.Projects) > 0 || available && !allTunnelProjectsClosed(s) {
		apiError(w, 409, "confirm all projects closed before changing certificates")
		return
	}
	dir, err := m.certDir(true)
	if err == nil {
		err = tunnelGenerateCerts(dir)
	}
	if err != nil {
		apiError(w, 409, "unable to generate tunnel certificates")
		return
	}
	m.writeView(w, c, s, available)
}

// DNS names use literal ASCII labels; disallow wildcards, numeric-only dotted names, URLs and IP literals.
func tunnelDNS(host string) bool {
	if len(host) == 0 || len(host) > 253 || strings.HasSuffix(host, ".") {
		return false
	}
	labels := strings.Split(host, ".")
	for _, l := range labels {
		if !hostnamePattern.MatchString(l) {
			return false
		}
	}
	last := labels[len(labels)-1]
	return strings.ContainsAny(strings.ToLower(last), "abcdefghijklmnopqrstuvwxyz")
}
func tunnelDomain(host string) bool { return strings.Contains(host, ".") && tunnelDNS(host) }
func tunnelEndpoint(value string) bool {
	ap, err := netip.ParseAddrPort(value)
	return err == nil && ap.String() == value && ap.Port() != 0 && ap.Addr().Is4() && ap.Addr().IsGlobalUnicast()
}
func tunnelValidToken(t string) bool {
	if len(t) > 4096 || strings.Contains(t, "{{") {
		return false
	}
	for _, c := range t {
		if c < 33 || c > 126 {
			return false
		}
	}
	return true
}
func tunnelIndex(c tunnelConfig, id string) int {
	return slices.IndexFunc(c.Projects, func(p tunnelProject) bool { return p.ID == id })
}

// edit changes only encrypted drafts, never sends a traffic-generating command or writes the legacy store.
func (m *tunnelManager) edit(w http.ResponseWriter, action string, in tunnelInput, c tunnelConfig, s devtunnel.Status, available bool) {
	switch action {
	case "save-server":
		if !available && len(c.Projects) > 0 || available && !allTunnelProjectsClosed(s) {
			apiError(w, 409, "confirm all projects closed before changing server")
			return
		}
		server := strings.TrimSpace(in.server.Server)
		if server != "" && !tunnelEndpoint(server) || !tunnelValidToken(in.server.Token) {
			apiError(w, 400, "invalid tunnel server or token")
			return
		}
		if in.server.Servers != nil && server != "" {
			apiError(w, 400, "specify either server or servers")
			return
		}
		if in.server.Servers != nil {
			if msg := applyTunnelServers(&c, *in.server.Servers); msg != "" {
				code := 400
				if strings.Contains(msg, "cannot remove") || strings.Contains(msg, "too many") {
					code = 409
				}
				apiError(w, code, msg)
				return
			}
		} else if server != "" && !applyLegacyTunnelServer(&c, server) {
			apiError(w, 409, "use the server list to update multiple tunnel servers")
			return
		}
		if in.server.Token != "" {
			c.Token = in.server.Token
		}
	case "save-project":
		p := in.project
		p.Name = strings.TrimSpace(p.Name)
		p.Domain = strings.ToLower(p.Domain)
		if !validName(p.Name) || strings.IndexFunc(p.Name, unicode.IsControl) >= 0 || p.Domain != "" && !tunnelDomain(p.Domain) || !tunnelEndpoint(p.Target) {
			apiError(w, 400, "invalid name, domain or IP:port")
			return
		}
		if !devtunnel.ValidDurationMinutes(p.DurationMinutes) {
			apiError(w, 400, "开启时长无效，请填写正整数分钟，数值过大时请缩短时长。")
			return
		}
		if p.ID == "" {
			if len(c.Projects) >= 256 {
				apiError(w, 409, "project limit reached")
				return
			}
			if msg := bindTunnelProjectServer(c, &p, ""); msg != "" {
				apiError(w, 400, msg)
				return
			}
			var err error
			p.ID, err = randomToken()
			if err != nil {
				apiError(w, 500, "cannot allocate project ID")
				return
			}
			c.Projects = append(c.Projects, p)
		} else {
			i := tunnelIndex(c, p.ID)
			if i < 0 {
				apiError(w, 404, "project not found")
				return
			}
			if !closedProject(s, available, p.ID) {
				apiError(w, 409, "confirm project closed before editing")
				return
			}
			// Empty domain keeps the stored value; clients only receive redacted domains and must re-enter to change.
			if p.Domain == "" {
				p.Domain = c.Projects[i].Domain
			}
			if msg := bindTunnelProjectServer(c, &p, c.Projects[i].ServerID); msg != "" {
				apiError(w, 400, msg)
				return
			}
			c.Projects[i] = p
		}
	case "delete-project":
		i := tunnelIndex(c, in.op.ID)
		if i < 0 {
			apiError(w, 404, "project not found")
			return
		}
		if !closedProject(s, available, in.op.ID) {
			apiError(w, 409, "confirm project closed before deleting")
			return
		}
		c.Projects = slices.Delete(c.Projects, i, i+1)
	}
	if err := saveTunnelConfig(m.dir, c); err != nil {
		apiError(w, 500, "unable to save tunnel configuration")
		return
	}
	m.writeView(w, c, s, available)
}

// openCA checks local relay configuration; it does not claim that a VPS is reachable.
func (m *tunnelManager) openCA(c tunnelConfig) (string, bool) {
	if len(c.Servers) == 0 || c.Token == "" || !tunnelValidToken(c.Token) {
		return "", false
	}
	for _, item := range c.Servers {
		if !tunnelEndpoint(item.Server) {
			return "", false
		}
	}
	dir, err := m.certDir(false)
	if err != nil {
		return "", false
	}
	ca, err := tunnelCAPem(dir)
	return ca, err == nil && ca != ""
}

// prepareTunnelOpen checks the confirmed configuration under the mutation gate.
// Only populate q with credentials from the same snapshot that passed the check.
func (m *tunnelManager) prepareTunnelOpen(w http.ResponseWriter, q *devtunnel.Request, c tunnelConfig, p tunnelProject, confirmed string) bool {
	relay, ok := tunnelProjectServer(c, p)
	if !ok || !tunnelEndpoint(relay.Server) {
		apiError(w, 409, "project server is not configured")
		return false
	}
	ca, ready := m.openCA(c)
	if !ready {
		apiError(w, 409, "server, token or certificate is not ready")
		return false
	}
	revision, err := tunnelOpenRevision(p, relay, c.Token, ca)
	if err != nil {
		apiError(w, 500, "unable to validate tunnel confirmation")
		return false
	}
	if confirmed == "" || confirmed != revision {
		apiError(w, 409, "隧道配置已变化或确认已失效，请刷新后重新确认开启。")
		return false
	}
	q.Server = relay.Server
	q.Token = c.Token
	q.CAPem = ca
	q.Domain = p.Domain
	q.DurationSeconds = int64(p.DurationMinutes) * 60
	return true
}

// operate sends an approved target-only TCP probe even for a draft. Opening requires isolation,
// exact relay credentials, a domain and a closed project — no global arming switch.
func (m *tunnelManager) operate(ctx context.Context, w http.ResponseWriter, action string, op tunnelOperation, c tunnelConfig, s devtunnel.Status, available bool) {
	id := op.ID
	if !available {
		apiError(w, 503, "tunnel runner unavailable; state unknown")
		return
	}
	q := devtunnel.Request{Action: action}
	switch action {
	case "enable":
		// Kept for older clients/tests; the UI no longer exposes a master switch.
		if !s.Isolated {
			apiError(w, 403, "runner isolation is not verified")
			return
		}
		if _, ok := m.openCA(c); !ok {
			apiError(w, 409, "server, token and certificate must be configured before opening projects")
			return
		}
		if len(c.Servers) > 0 {
			q.Server = c.Servers[0].Server
		}
	case "disable":
	case "close", "open", "probe":
		i := tunnelIndex(c, id)
		if i < 0 {
			apiError(w, 404, "project not found")
			return
		}
		q.ProjectID = id
		if action == "close" {
			break
		}
		p := c.Projects[i]
		if !tunnelEndpoint(p.Target) || !s.PermitsTarget(p.Target) {
			apiError(w, 403, "target not approved or isolation unverified")
			return
		}
		q.Target = p.Target
		if action == "probe" {
			break
		}
		if !tunnelDomain(p.Domain) || !devtunnel.ValidDurationMinutes(p.DurationMinutes) || !closedProject(s, true, id) {
			apiError(w, 409, "project domain, duration or state is not ready")
			return
		}
		// Drafts may share a domain. The runner also enforces exclusivity atomically at launch.
		for _, other := range c.Projects {
			if other.ID != id && other.Domain == p.Domain && !closedProject(s, true, other.ID) {
				apiError(w, 409, fmt.Sprintf("请先关闭使用该域名的项目“%s”，再开启此项目。", other.Name))
				return
			}
		}
		if !m.prepareTunnelOpen(w, &q, c, p, op.OpenRevision) {
			return
		}
	}
	s, err := m.call(ctx, q)
	if err != nil {
		var rejection tunnelRejection
		if errors.As(err, &rejection) && int(rejection) >= 400 && int(rejection) < 600 {
			apiError(w, int(rejection), "runner rejected the operation; refresh status")
		} else {
			apiError(w, 503, "runner acknowledgement unavailable; refresh status")
		}
		return
	}
	if action == "disable" || action == "close" {
		s, err = m.confirmClosed(ctx, action, id, s)
		if err != nil {
			apiError(w, 503, "closure not confirmed; refresh status")
			return
		}
	}
	if (action == "probe" || action == "open") && !s.PermitsTarget(q.Target) {
		apiError(w, 403, "runner did not confirm target approval")
		return
	}
	if action == "enable" && (!s.Enabled || !s.Isolated) || action == "open" && (!s.Isolated || projectState(s, true, id).State != "open") {
		apiError(w, 409, "runner did not confirm the requested state")
		return
	}
	m.writeView(w, c, s, true)
}

// confirmClosed waits briefly for terminating children; never reports global shutdown on an uncertain reply.
func (m *tunnelManager) confirmClosed(ctx context.Context, action, id string, s devtunnel.Status) (devtunnel.Status, error) {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	for {
		if action == "disable" && !s.Enabled && allTunnelProjectsClosed(s) || action == "close" && closedProject(s, true, id) {
			return s, nil
		}
		select {
		case <-ctx.Done():
			return s, ctx.Err()
		case <-time.After(75 * time.Millisecond):
		}
		var err error
		s, err = m.call(ctx, devtunnel.Request{Action: "status"})
		if err != nil {
			return s, err
		}
	}
}
