package twin

import "github.com/parallel-preview/parallelpreview/server/lang"

// BrowserLang is the tester's browser language for an account language: zh-Hant (or none) opens zh-TW.
func BrowserLang(code string) string {
	switch code {
	case "", lang.ZhHant:
		return "zh-TW"
	}
	return code
}
