package sub

import "testing"

func TestSubPageLanguage(t *testing.T) {
	cases := []struct {
		cookie string
		accept string
		lang   string
		dir    string
	}{
		{"", "", "en-US", "ltr"},
		{"fa_IR", "en-US,en;q=0.9", "fa-IR", "rtl"},
		{"ar-EG", "", "ar-EG", "rtl"},
		{"", "fa-IR,fa;q=0.9,en;q=0.8", "fa-IR", "rtl"},
		{"zh_CN", "", "zh-CN", "ltr"},
		{"en_US", "", "en-US", "ltr"},
	}
	for _, tc := range cases {
		lang, dir := subPageLanguage(tc.cookie, tc.accept)
		if lang != tc.lang || dir != tc.dir {
			t.Errorf("subPageLanguage(%q, %q) = (%q, %q), want (%q, %q)", tc.cookie, tc.accept, lang, dir, tc.lang, tc.dir)
		}
	}
}
