package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
)

type AppliedRule struct {
	Path     string `json:"path"`
	RuleID   string `json:"rule_id"`
	Decision string `json:"decision"`
}

// Restore uses the verified payload, never these informational rules.
type PolicyRecord struct {
	Version         int           `json:"version"`
	ConfigDigest    string        `json:"config_sha256"`
	DecisionsDigest string        `json:"decisions_sha256"`
	Applied         []AppliedRule `json:"applied"`
	Omitted         int           `json:"omitted,omitempty"`
}

func (p PlanResult) configDigest() string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	_ = enc.Encode(p.UserExclusions)
	_ = enc.Encode(p.AlwaysKeep)
	return hex.EncodeToString(h.Sum(nil))
}
func (p PlanResult) policyRecord() *PolicyRecord {
	if p.PolicyVersion == 0 {
		return nil
	}
	r := &PolicyRecord{Version: p.PolicyVersion, ConfigDigest: p.configDigest(), Applied: []AppliedRule{}}
	h := sha256.New()
	enc := json.NewEncoder(h)
	size := 0
	for _, f := range p.Findings {
		a := AppliedRule{f.Path, f.RuleID, f.Decision}
		_ = enc.Encode(a)
		size += len(a.Path) + len(a.RuleID) + len(a.Decision)
		if len(r.Applied) >= 256 || size > 32<<10 {
			r.Omitted++
			continue
		}
		r.Applied = append(r.Applied, a)
	}
	r.DecisionsDigest = hex.EncodeToString(h.Sum(nil))
	return r
}
func (r *PolicyRecord) valid() bool {
	if r == nil {
		return true
	}
	if r.Version <= 0 || r.Omitted < 0 || len(r.Applied) > 256 || r.Applied == nil || !lowerHex(r.ConfigDigest, 64) || !lowerHex(r.DecisionsDigest, 64) {
		return false
	}
	for _, a := range r.Applied {
		if !validConfigRel(a.Path) || a.RuleID == "" || (a.Decision != "keep" && a.Decision != "partial" && a.Decision != "exclude") {
			return false
		}
	}
	return true
}
func samePolicy(a, b *PolicyRecord) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Version == b.Version && a.ConfigDigest == b.ConfigDigest && a.DecisionsDigest == b.DecisionsDigest && a.Omitted == b.Omitted && slices.Equal(a.Applied, b.Applied)
}
