package cli

import (
	"bytes"
	"strings"
	"testing"
	"unicode"

	"project-archive/internal/archive"
)

func TestPrintPlanExplainsDecisionsWithoutTerminalControls(t *testing.T) {
	plan := archive.PlanResult{
		PolicyVersion:  1,
		UserExclusions: []string{"notes\r"},
		AlwaysKeep:     []string{"cache/manual\u202e"},
		Excluded:       []string{"cache/generated"},
		Findings: []archive.Finding{
			{Subproject: ".", Ecosystem: "Python", Path: "cache", RuleID: "python.pycache", Evidence: "file\x1b[31m", Reason: "cache\nkompilasi", Decision: "partial", ExcludedBytes: 2048, ProtectedEntries: 2},
			{Subproject: "apps/web", Ecosystem: "Node", Path: "apps/web/node_modules", RuleID: "node.modules", Decision: "keep", ProtectedEntries: 1},
		},
	}
	var buf bytes.Buffer
	if err := printPlan(&buf, plan); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"Kebijakan otomatis (v1)", "byte logis sebelum kompresi", "Dikecualikan sebagian: cache", "2.00 KiB tidak masuk arsip", "2 entri dilindungi",
		"Dipertahankan: apps/web/node_modules", "0 B tidak masuk arsip", "Subproyek: apps/web", "python.pycache", `file\x1b[31m`, `cache\nkompilasi`,
		"Pengecualian literal pengguna:", `notes\r`, "Override: selalu simpan", `cache/manual\u202e`, "cache/generated",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%q tidak terlihat: %s", want, out)
		}
	}
	if strings.Contains(out, "cache\nkompilasi") {
		t.Fatal("alasan dapat menyisipkan baris terminal")
	}
	for _, r := range out {
		if (unicode.IsControl(r) && r != '\n') || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			t.Fatalf("kontrol mentah di output manusia: %q", out)
		}
	}
}
