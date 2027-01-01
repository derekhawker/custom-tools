package cli

import "testing"

func TestIsTestPath(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{"internal/store/store_test.go", true},
		{"src/app.test.ts", true},
		{"src/app.spec.tsx", true},
		{"__tests__/helper.js", true},
		{"tests/integration.rs", true},
		{"nested/MyTest.java", true},
		{"nested/MyIT.java", true},
		{"testdata/fixture.go", false},
		{"internal/contest/helper.go", false},
		{"src/attest.ts", false},
	}
	for _, tt := range tests {
		if got := isTestPath(tt.path); got != tt.want {
			t.Errorf("isTestPath(%q) = %t, want %t", tt.path, got, tt.want)
		}
	}
}

func TestPathFilterGlobs(t *testing.T) {
	filter, err := newPathFilter(true, []string{"**/*.go", "!vendor/**", "*.ts"})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		path string
		want bool
	}{
		{"main.go", true},
		{"internal/app/main.go", true},
		{"internal/app/main_test.go", false},
		{"vendor/dep/dep.go", false},
		{"src/app.ts", true},
		{"src/app.js", false},
	}
	for _, tt := range tests {
		if got := filter.allows(tt.path); got != tt.want {
			t.Errorf("allows(%q) = %t, want %t", tt.path, got, tt.want)
		}
	}

	if _, err := newPathFilter(false, []string{"["}); err == nil {
		t.Fatal("expected invalid glob error")
	}
	if _, err := newPathFilter(false, []string{"!"}); err == nil {
		t.Fatal("expected empty negated glob error")
	}
}
