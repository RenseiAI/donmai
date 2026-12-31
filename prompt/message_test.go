package prompt

import "testing"

func TestEndsWithMessage(t *testing.T) {
	for _, tc := range []struct {
		text, message string
		want          bool
	}{
		{"go", "go", true},
		{"Prior work.\n\nAnswer this one:\n\ngo\n", " go ", true},
		{"Prior work.\n\n  go \n", "  go \n", true},
		{"Prior work.\n\n\tgo", "\tgo", true},
		{"Prior work.\r\ngo", "go", true},
		{"Prior work.\nfirst line\nsecond line", "first line\nsecond line", true},
		{"Implement the login goal and open a pull request.", "go", false},
		{"Ready to go", "go", false},
		{"Prior work.\ngo\nMore context.", "go", false},
		{"Prior work.", "", false},
		{"", "go", false},
	} {
		if got := EndsWithMessage(tc.text, tc.message); got != tc.want {
			t.Errorf("EndsWithMessage(%q, %q) = %v", tc.text, tc.message, got)
		}
	}
}
