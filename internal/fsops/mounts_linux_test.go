package fsops

import (
	"strings"
	"testing"
)

func TestMountInfoUnder(t *testing.T) {
	const mounts = `41 28 8:1 / / rw,relatime shared:1 - ext4 /dev/root rw
42 41 8:1 /different/source /projects/repo rw,relatime shared:3 master:1 - ext4 /dev/root rw
43 41 8:1 /elsewhere /projects/with\040space\134dir/mounted\011dir\012name rw - ext4 /dev/root rw
44 41 8:1 /elsewhere /projects/neighbor/mount rw - ext4 /dev/root rw
`
	for _, tc := range []struct {
		name, path string
		want       bool
	}{
		{"same-device bind mount", "/projects/repo", true},
		{"mount below source", "/projects", true},
		{"escaped characters", "/projects/with space\\dir/mounted\tdir\nname", true},
		{"escaped parent", "/projects/with space\\dir", true},
		{"prefix of sibling", "/projects/neigh", false},
		{"enclosing mount alone", "/projects/repo/subdir", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mountInfoUnder(strings.NewReader(mounts), tc.path)
			if err != nil || got != tc.want {
				t.Fatalf("mountInfoUnder(%q) = %t, %v; want %t, nil", tc.path, got, err, tc.want)
			}
		})
	}
}

func TestMountInfoRejectsMalformedInput(t *testing.T) {
	for _, input := range []string{
		"",
		"42 41 8:1 / /project rw",
		`42 41 8:1 / /project\077child rw - ext4 /dev/root rw`,
		`42 41 8:1 / /project\01 rw - ext4 /dev/root rw`,
		`42 41 8:1 / not-absolute rw - ext4 /dev/root rw`,
	} {
		if _, err := mountInfoUnder(strings.NewReader(input), "/project"); err == nil {
			t.Errorf("malformed mount table accepted: %q", input)
		}
	}
}
