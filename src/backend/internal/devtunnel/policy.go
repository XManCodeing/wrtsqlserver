package devtunnel

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const policyDir = "/policy"
const maxFile = 64 << 10

var errPolicy = errors.New("isolation proof unavailable")

type policy struct {
	Server       string   `json:"server"`
	Targets      []string `json:"targets"`
	TargetLAN    string   `json:"targetLan,omitempty"`
	ExcludeHosts []string `json:"excludeHosts,omitempty"`
}
type proof struct {
	SHA256    string `json:"sha256"`
	ExpiresAt int64  `json:"expiresAt"`
}

type policyStore struct {
	dir           string
	allowLoopback bool
}

func parseJSON(raw []byte, dst any) error {
	// Reject duplicate fields and case-folded aliases rather than accepting ambiguous policy.
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, e := dec.Token()
	if e != nil || tok != json.Delim('{') {
		return errPolicy
	}
	keys := map[string]bool{}
	for dec.More() {
		k, e := dec.Token()
		if e != nil {
			return errPolicy
		}
		key, ok := k.(string)
		if !ok || keys[key] {
			return errPolicy
		}
		keys[key] = true
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return errPolicy
		}
	}
	var canon map[string]json.RawMessage
	dec = json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(dst) != nil || dec.Decode(&struct{}{}) != io.EOF {
		return errPolicy
	}
	b, e := json.Marshal(dst)
	if e != nil || json.Unmarshal(b, &canon) != nil {
		return errPolicy
	}
	for k := range keys {
		if _, ok := canon[k]; !ok {
			return errPolicy
		}
	}
	return nil
}

var denied = func() []netip.Prefix {
	var result []netip.Prefix
	for _, s := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4"} {
		result = append(result, netip.MustParsePrefix(s))
	}
	return result
}()

func validEndpoint(s string, testLoopback bool) bool {
	ap, e := netip.ParseAddrPort(s)
	if e != nil || ap.String() != s || !ap.Addr().Is4() || ap.Port() == 0 {
		return false
	}
	ip := ap.Addr()
	if ip.IsLoopback() {
		return testLoopback
	}
	if !ip.IsGlobalUnicast() {
		return false
	}
	for _, p := range denied {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}
func boundedFile(path string) ([]byte, error) {
	fi, e := os.Lstat(path)
	if e != nil || !fi.Mode().IsRegular() || fi.Size() > maxFile {
		return nil, errPolicy
	}
	f, e := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if e != nil {
		return nil, errPolicy
	}
	defer f.Close()
	fi2, e := f.Stat()
	if e != nil || !os.SameFile(fi, fi2) {
		return nil, errPolicy
	}
	b, e := io.ReadAll(io.LimitReader(f, maxFile+1))
	if e != nil || len(b) > maxFile {
		return nil, errPolicy
	}
	return b, nil
}
func (s policyStore) load(now time.Time) (policy, int64, error) {
	var p policy
	var v proof
	b, e := boundedFile(filepath.Join(s.dir, "policy.json"))
	var wire struct {
		Server       *string  `json:"server"`
		Targets      []string `json:"targets"`
		TargetLAN    string   `json:"targetLan,omitempty"`
		ExcludeHosts []string `json:"excludeHosts,omitempty"`
	}
	if e != nil || parseJSON(b, &wire) != nil || wire.Server == nil || wire.Targets == nil {
		return policy{}, 0, errPolicy
	}
	p = policy{Server: *wire.Server, Targets: wire.Targets, TargetLAN: wire.TargetLAN, ExcludeHosts: wire.ExcludeHosts}
	if (p.Server != "" && !validServerSpec(p.Server, s.allowLoopback)) || len(p.Targets) > 256 || !p.validTargetScope() {
		return policy{}, 0, errPolicy
	}
	seen := map[string]bool{}
	for _, t := range p.Targets {
		if !validEndpoint(t, s.allowLoopback) || seen[t] {
			return policy{}, 0, errPolicy
		}
		seen[t] = true
	}
	raw, e := boundedFile(filepath.Join(s.dir, "verified.json"))
	h := sha256.Sum256(b)
	if e != nil || parseJSON(raw, &v) != nil || v.SHA256 != hex.EncodeToString(h[:]) || v.ExpiresAt <= now.Unix() {
		return policy{}, 0, errPolicy
	}
	return p, v.ExpiresAt, nil
}

// validServerSpec accepts a pinned IPv4:port or "*:port" (any public IPv4 on that port).
func validServerSpec(s string, testLoopback bool) bool {
	if strings.HasPrefix(s, "*:") {
		port, e := strconv.Atoi(s[2:])
		return e == nil && port >= 1 && port <= 65535 && port != 6379 && port != 16379 && port != 18080 && s == "*:"+strconv.Itoa(port)
	}
	return validEndpoint(s, testLoopback)
}

func (p policy) permits(server, target string) bool {
	if server == "" || !p.permitsTarget(target) {
		return false
	}
	if strings.HasPrefix(p.Server, "*:") {
		ap, e := netip.ParseAddrPort(server)
		return e == nil && validEndpoint(server, false) && "*:"+strconv.Itoa(int(ap.Port())) == p.Server
	}
	return server == p.Server
}

// A scope is optional. Without one, only the original exact endpoints are authorized.
func (p policy) validTargetScope() bool {
	if p.TargetLAN == "" {
		return len(p.Targets) != 0 && len(p.ExcludeHosts) == 0
	}
	lan, err := netip.ParsePrefix(p.TargetLAN)
	if err != nil || !lan.Addr().Is4() || !lan.Addr().IsPrivate() || lan.Bits() < 16 || lan.Bits() > 30 ||
		lan.Masked().String() != p.TargetLAN || lan.Overlaps(netip.MustParsePrefix("172.31.254.0/30")) ||
		len(p.ExcludeHosts) < 1 || len(p.ExcludeHosts) > 64 {
		return false
	}
	for i, host := range p.ExcludeHosts {
		ip, err := netip.ParseAddr(host)
		if err != nil || !lanHost(lan, ip) || slices.Contains(p.ExcludeHosts[:i], host) {
			return false
		}
	}
	return true
}

func lanHost(lan netip.Prefix, ip netip.Addr) bool {
	return lan.Contains(ip) && ip != lan.Addr() && lan.Contains(ip.Next())
}

func (p policy) permitsTarget(target string) bool {
	if p.TargetLAN == "" {
		return slices.Contains(p.Targets, target)
	}
	ap, err := netip.ParseAddrPort(target)
	if err != nil || !validEndpoint(target, false) || slices.Contains(p.ExcludeHosts, ap.Addr().String()) {
		return false
	}
	switch ap.Port() {
	case 6379, 16379, 18080:
		return false
	}
	lan, err := netip.ParsePrefix(p.TargetLAN)
	if err != nil {
		return false
	}
	if lan.Contains(ap.Addr()) {
		return lanHost(lan, ap.Addr())
	}
	return slices.Contains(p.Targets, target)
}

// PermitsTarget applies the same rules on the relay side using only the verified runner snapshot.
func (s Status) PermitsTarget(target string) bool {
	p := policy{Targets: s.Targets, TargetLAN: s.TargetLAN, ExcludeHosts: s.ExcludeHosts}
	return s.Isolated && p.validTargetScope() && p.permitsTarget(target)
}

// WriteVerifiedProof is host-side only. Pass the exact policy bytes checked by
// the host isolation verifier, NOT a later re-read. The runner never calls it.
func WriteVerifiedProof(dir string, verifiedPolicy []byte, expiresAt time.Time) error {
	h := sha256.Sum256(verifiedPolicy)
	b, e := json.Marshal(proof{hex.EncodeToString(h[:]), expiresAt.Unix()})
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(dir, ".proof-*")
	if e != nil {
		return e
	}
	if e = f.Chmod(0644); e != nil {
		f.Close()
		os.Remove(f.Name())
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(b); e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e != nil {
		return e
	}
	if ce != nil {
		return ce
	}
	if e = os.Rename(f.Name(), filepath.Join(dir, "verified.json")); e != nil {
		return e
	}
	d, e := os.Open(dir)
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
