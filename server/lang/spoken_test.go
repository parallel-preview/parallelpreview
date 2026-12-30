package lang

import (
	"slices"
	"testing"
)

func TestSpokenFollowsTheBrowser(t *testing.T) {
	for in, want := range map[string][]string{
		"ar-MA,ar;q=0.9,en-US;q=0.8,en;q=0.7": {"ar", En},
		"th-TH":                               {"th"},
		"pt-BR,pt;q=0.9,en-US;q=0.8,en;q=0.7": {"pt", En},
		"zh-TW,zh;q=0.9,en-US;q=0.8,en;q=0.7": {ZhHant, En},
		"zh-CN":                               {ZhHant},
		"ja,en-US;q=0.9,en;q=0.8":             {Ja, En},
		"en-US,en;q=0.9":                      {En},
		"en":                                  {En},
		"en;q=0.5,cs;q=0.9":                   {"cs", En},
		"en-BD,en-US;q=0.9,en;q=0.8":          {En, "bn"},
		"en-TW":                               {En, ZhHant},
		"en-US,en;q=0.9,ar;q=0.8":             {En, "ar"},
		"fr-MA":                               {"fr", "ar"},
		"iw-IL":                               {"he"},
		"lo-LA,th;q=0.9,en;q=0.8":             {"th", En},
		"lo-LA":                               nil,
		"de-DE,fr;q=0.9,it;q=0.8,es;q=0.7,en;q=0.6": {"de", "fr", "it"},
		"*":                           nil,
		"":                            nil,
		"not a language, at all; q=x": nil,
	} {
		if got := Spoken(in); !slices.Equal(got, want) {
			t.Errorf("Spoken(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEverySupportedLanguageCanBeSpoken(t *testing.T) {
	for _, l := range Supported {
		if got := Spoken(l); !slices.Equal(got, []string{l}) {
			t.Errorf("Spoken(%q) = %q", l, got)
		}
	}
}
