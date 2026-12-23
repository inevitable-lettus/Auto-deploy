package version

import "testing"

func TestCompare(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"1.10.0", "1.9.0", 1}, {"1.4", "1.4.0.0", 0}, {"2", "10", -1}, {"26.52.1", "27.1", -1}, {"1.0.0.1", "1", 1},
	} {
		a, err := Parse(c.a)
		if err != nil {
			t.Fatal(err)
		}
		b, err := Parse(c.b)
		if err != nil {
			t.Fatal(err)
		}
		if got := a.Compare(b); got != c.want {
			t.Errorf("Compare(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestMatch(t *testing.T) {
	p, err := ParsePattern("v{version}-prod")
	if err != nil {
		t.Fatal(err)
	}
	for tag, want := range map[string]string{
		"v1.4.0-prod": "1.4.0", "v2-prod": "2", "v1.4.0-staging": "", "v1.4.0": "", "v-prod": "", "v1..2-prod": "",
		"v1.2.3.4.5-prod": "", "v1.4.0-rc1-prod": "", "v+1-prod": "", "v99999999999999999999999-prod": "", "xv1-prod": "",
	} {
		v, ok := p.Match(tag)
		if ok != (want != "") || v.String() != want {
			t.Errorf("Match(%q) = %q, %v; want %q", tag, v, ok, want)
		}
	}
	// The prefix and suffix must not overlap.
	p, _ = ParsePattern("ab{version}b")
	if _, ok := p.Match("ab"); ok {
		t.Error("overlapping prefix and suffix matched")
	}
	for _, bad := range []string{"v1-prod", "{version}{version}", "v{version} prod", "v{version}-{env}"} {
		if _, err := ParsePattern(bad); err == nil {
			t.Errorf("ParsePattern(%q) accepted", bad)
		}
	}
}
