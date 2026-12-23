package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"unicode"
)

const tunnelLegacyServerID = "legacy"
const tunnelServerLimit = 8

// normalizeTunnelConfig migrates a missing list, never an explicitly emptied one.
// Keep the legacy address and unbound projects in sync with the first configured relay.
func normalizeTunnelConfig(c *tunnelConfig) {
	if c.Servers == nil && tunnelEndpoint(c.Server) {
		c.Servers = []tunnelServer{{ID: tunnelLegacyServerID, Name: "默认", Server: c.Server}}
	}
	first := ""
	if len(c.Servers) > 0 {
		c.Server = c.Servers[0].Server
		first = c.Servers[0].ID
	} else {
		c.Server = ""
	}
	for i := range c.Projects {
		if c.Projects[i].ServerID == "" && first != "" {
			c.Projects[i].ServerID = first
		}
	}
}

// tunnelServerIndex returns the list index of one relay ID, or -1 if missing.
func tunnelServerIndex(c tunnelConfig, id string) int {
	for i, s := range c.Servers {
		if s.ID == id {
			return i
		}
	}
	return -1
}

// tunnelProjectServer resolves the relay a project should open against. Empty IDs fall back to the first server.
func tunnelProjectServer(c tunnelConfig, p tunnelProject) (tunnelServer, bool) {
	id := p.ServerID
	if id == "" && len(c.Servers) > 0 {
		id = c.Servers[0].ID
	}
	i := tunnelServerIndex(c, id)
	if i < 0 {
		return tunnelServer{}, false
	}
	return c.Servers[i], true
}

// A process-local key keeps redacted IPs, domains and tokens out of public
// checksums. Restarting the panel safely invalidates pending confirmations.
var tunnelRevisionKey = sync.OnceValues(randomToken)

// tunnelOpenRevision binds an open to its exact stored project, selected relay
// and shared credentials. Other projects and transient runner status are excluded.
func tunnelOpenRevision(p tunnelProject, relay tunnelServer, token, ca string) (string, error) {
	key, err := tunnelRevisionKey()
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, []byte(key))
	if err := json.NewEncoder(mac).Encode([]any{p, relay, token, ca}); err != nil {
		return "", err
	}
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// tunnelServerUsed reports whether any saved project still points at the relay.
func tunnelServerUsed(c tunnelConfig, id string) bool {
	for _, p := range c.Projects {
		if p.ServerID == id {
			return true
		}
	}
	return false
}

// applyLegacyTunnelServer saves a validated address only when the old client can
// identify the destination unambiguously. False leaves the entire list untouched.
func applyLegacyTunnelServer(c *tunnelConfig, server string) bool {
	switch len(c.Servers) {
	case 0:
		c.Servers = []tunnelServer{{ID: tunnelLegacyServerID, Name: "默认", Server: server}}
	case 1:
		c.Servers[0].Server = server
	default:
		return false
	}
	normalizeTunnelConfig(c)
	return true
}

// applyTunnelServers replaces the relay list. Existing IDs keep a blank address; removed IDs must be unused.
func applyTunnelServers(c *tunnelConfig, incoming []tunnelServer) string {
	if len(incoming) > tunnelServerLimit {
		return "too many tunnel servers"
	}
	next := make([]tunnelServer, 0, len(incoming))
	seenID, seenAddr := map[string]bool{}, map[string]bool{}
	for _, item := range incoming {
		item.ID = strings.TrimSpace(item.ID)
		item.Name = strings.TrimSpace(item.Name)
		item.Server = strings.TrimSpace(item.Server)
		if !validName(item.Name) || strings.IndexFunc(item.Name, unicode.IsControl) >= 0 {
			return "invalid tunnel server name"
		}
		if item.ID == "" {
			if item.Server == "" || !tunnelEndpoint(item.Server) {
				return "invalid tunnel server or token"
			}
			id, err := randomToken()
			if err != nil {
				return "cannot allocate server ID"
			}
			item.ID = id
		} else {
			i := tunnelServerIndex(*c, item.ID)
			if i < 0 || seenID[item.ID] {
				return "unknown or duplicate tunnel server"
			}
			if item.Server == "" {
				item.Server = c.Servers[i].Server
			} else if !tunnelEndpoint(item.Server) {
				return "invalid tunnel server or token"
			}
		}
		if seenAddr[item.Server] {
			return "duplicate tunnel server address"
		}
		seenID[item.ID] = true
		seenAddr[item.Server] = true
		next = append(next, item)
	}
	for _, old := range c.Servers {
		if !seenID[old.ID] && tunnelServerUsed(*c, old.ID) {
			return "cannot remove a tunnel server still used by a project"
		}
	}
	c.Servers = next
	normalizeTunnelConfig(c)
	return ""
}

// bindTunnelProjectServer fills a missing project relay and rejects unknown IDs.
func bindTunnelProjectServer(c tunnelConfig, p *tunnelProject, stored string) string {
	p.ServerID = strings.TrimSpace(p.ServerID)
	if p.ServerID == "" {
		p.ServerID = stored
	}
	if p.ServerID == "" && len(c.Servers) > 0 {
		p.ServerID = c.Servers[0].ID
	}
	if p.ServerID == "" {
		return ""
	}
	if tunnelServerIndex(c, p.ServerID) < 0 {
		return "unknown tunnel server"
	}
	return ""
}
