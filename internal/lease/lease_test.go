package lease

import "testing"

// TestParseResourceCanonicalizesNumericIDs keeps one GPU (and one port) from
// being leased twice under two spellings of the same number. Without it
// "gpu:0" and "gpu:00" are different keys in the lease table, so two agents can
// each believe they own the same device.
func TestParseResourceCanonicalizesNumericIDs(t *testing.T) {
	cases := []struct {
		in   string
		want Resource
	}{
		{"gpu:0", "gpu:0"},
		{"gpu:00", "gpu:0"},
		{"gpu:+4", "gpu:4"},
		{"gpu:-0", "gpu:0"},
		{"gpu:7", "gpu:7"},
		{"port:8080", "port:8080"},
		{"port:08080", "port:8080"},
		{"port:+8080", "port:8080"},
		{"file:src/00.go", "file:src/00.go"},
		{"quota:api", "quota:api"},
	}
	for _, c := range cases {
		got, err := ParseResource(c.in)
		if err != nil {
			t.Fatalf("ParseResource(%q) errored: %v", c.in, err)
		}
		if got != c.want {
			t.Fatalf("ParseResource(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestParseResourceRejectsNonNumericIDs keeps the kind namespaces closed: an id
// that is not a number must not become a second, unrelated resource.
func TestParseResourceRejectsNonNumericIDs(t *testing.T) {
	for _, in := range []string{"gpu:", "gpu:abc", "gpu:1.5", "port:http", "port:0", "port:70000", "file:", "vram:0"} {
		if got, err := ParseResource(in); err == nil {
			t.Fatalf("ParseResource(%q) = %q, want an error", in, got)
		}
	}
}
