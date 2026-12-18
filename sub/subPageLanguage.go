package sub

import "strings"

// subPageLanguage picks the html lang/dir attributes for the standalone subscription
// page shell. The localizer middleware accepts the "lang" cookie or the first language
// tag in Accept-Language; template functions cannot read the request, so the handler
// resolves the same inputs here and passes the result as plain template data.
func subPageLanguage(cookie, acceptLanguage string) (lang, dir string) {
	raw := strings.TrimSpace(cookie)
	if raw == "" {
		raw = strings.TrimSpace(acceptLanguage)
		if i := strings.IndexByte(raw, ','); i >= 0 {
			raw = raw[:i]
		}
		if i := strings.IndexByte(raw, ';'); i >= 0 {
			raw = raw[:i]
		}
		raw = strings.TrimSpace(raw)
	}
	raw = strings.ReplaceAll(raw, "_", "-")
	if raw == "" {
		raw = "en-US"
	}
	primary := raw
	if i := strings.IndexByte(raw, '-'); i >= 0 {
		primary = raw[:i]
	}
	switch strings.ToLower(primary) {
	case "fa", "ar", "he", "iw", "ur", "ps", "yi":
		return raw, "rtl"
	default:
		return raw, "ltr"
	}
}
