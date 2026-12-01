package update

import "testing"

func TestParseVersion(t *testing.T) {
	for _, s := range []string{"1.2.3", "v1.2.3", "0.0.0", "1.2.3-rc.1", "1.2.3-alpha-1+build.5", "v10.20.30+meta"} {
		if _, err := ParseVersion(s); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, s := range []string{"", "v", "1.2", "1.2.3.4", "01.2.3", "1.2.x", "vv1.2.3", "1.2.3-", "1.2.3-01", "1.2.3+", "1.2.3-a..b", "1.2.3 ", "-1.2.3", "dev", "0.2.0-3-gabc-dirty+x y"} {
		if _, err := ParseVersion(s); err == nil {
			t.Errorf("%q: accepted", s)
		}
	}
	if v, _ := ParseVersion("v1.2.3-rc.1+b"); v.String() != "1.2.3-rc.1+b" || v.Tag() != "v1.2.3-rc.1+b" {
		t.Errorf("String/Tag = %q %q", v.String(), v.Tag())
	}
}

func TestCompareVersions(t *testing.T) {
	// Ascending semver precedence (spec section 11 example plus extras).
	order := []string{"0.9.9", "1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2",
		"1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.0.1", "1.1.0", "1.10.0", "2.0.0"}
	for i := range order {
		for j := range order {
			a, _ := ParseVersion(order[i])
			b, _ := ParseVersion(order[j])
			want := 0
			switch {
			case i < j:
				want = -1
			case i > j:
				want = 1
			}
			if got := a.Compare(b); got != want {
				t.Errorf("Compare(%s, %s) = %d, want %d", order[i], order[j], got, want)
			}
		}
	}
	a, _ := ParseVersion("1.0.0+a")
	b, _ := ParseVersion("v1.0.0+b")
	if a.Compare(b) != 0 {
		t.Error("build metadata must not affect precedence")
	}
}
