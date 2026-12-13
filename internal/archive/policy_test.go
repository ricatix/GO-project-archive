package archive

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestBoundedPolicyRecord(t *testing.T) {
	p := PlanResult{PolicyVersion: 1}
	for i := range 400 {
		p.Findings = append(p.Findings, Finding{Path: fmt.Sprintf("%s-%05d", strings.Repeat("x", 400), i), RuleID: "cargo.target", Decision: "exclude"})
	}
	r := p.policyRecord()
	if r.Omitted == 0 || len(r.Applied)+r.Omitted != len(p.Findings) || !r.valid() {
		t.Fatal("missing or invalid decision summary")
	}
	data, e := json.Marshal(r)
	if e != nil || len(data) >= maxManifestSize {
		t.Fatal(len(data), e)
	}
	p.Findings[len(p.Findings)-1].Decision = "keep"
	if samePolicy(r, p.policyRecord()) {
		t.Fatal("different truncated decision history compares equal")
	}
}
func TestPolicyReceiptCompatibility(t *testing.T) {
	p := PlanResult{PolicyVersion: 1, Source: "/test", SourceRel: "test", AlwaysKeep: []string{}, UserExclusions: []string{}}
	m := Manifest{SourceRel: "test"}
	r := runReceipt{Source: p.Source, Manifest: m}
	if !r.matches(p, m, "") {
		t.Fatal("existing receipt with legacy policy no longer resumable")
	}
	p.AlwaysKeep = []string{"vendor/acme"}
	if r.matches(p, m, "") {
		t.Fatal("old receipt reused after new keep override")
	}
	r.Manifest.Policy = p.policyRecord()
	if !r.matches(p, m, "") {
		t.Fatal("matching policy refused")
	}
	p.AlwaysKeep = nil
	if r.matches(p, m, "") {
		t.Fatal("changed policy accepted")
	}
}
