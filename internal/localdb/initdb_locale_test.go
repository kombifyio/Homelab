package localdb

import "testing"

// Regression: a Linux host or service without a UTF-8 locale initialised a
// SQL_ASCII cluster, and migration 199 (chr() of Go's whitespace set) then
// refused every fresh installation. A new cluster is UTF8 everywhere; the
// locale stays the host's only where it already admits UTF8.
func TestInitdbLocaleAdmitsUTF8OnEveryHost(t *testing.T) {
	cases := []struct {
		name string
		goos string
		env  map[string]string
		want string
	}{
		{"windows always C", "windows", map[string]string{"LANG": "de_DE.UTF-8"}, "C"},
		{"no locale", "linux", nil, "C"},
		{"C", "linux", map[string]string{"LANG": "C"}, "C"},
		{"POSIX via LC_ALL", "linux", map[string]string{"LC_ALL": "POSIX", "LANG": "en_US.UTF-8"}, "C"},
		{"legacy code set", "linux", map[string]string{"LANG": "de_DE.ISO-8859-1"}, "C"},
		{"legacy collation under UTF-8 LANG", "linux", map[string]string{"LANG": "en_US.UTF-8", "LC_COLLATE": "de_DE.ISO-8859-1"}, "C"},
		{"C.UTF-8 kept", "linux", map[string]string{"LANG": "C.UTF-8"}, ""},
		{"utf8 spelling kept", "linux", map[string]string{"LANG": "en_US.utf8"}, ""},
		{"modifier kept", "linux", map[string]string{"LANG": "de_DE.UTF-8@euro"}, ""},
		{"LC_ALL overrides a legacy LANG", "linux", map[string]string{"LC_ALL": "en_US.UTF-8", "LANG": "C"}, ""},
		{"categories without LANG", "darwin", map[string]string{"LC_CTYPE": "en_US.UTF-8", "LC_COLLATE": "en_US.UTF-8"}, ""},
	}
	for _, tc := range cases {
		getenv := func(key string) string { return tc.env[key] }
		if got := initdbLocale(tc.goos, getenv); got != tc.want {
			t.Errorf("%s: initdbLocale = %q, want %q", tc.name, got, tc.want)
		}
	}
}
