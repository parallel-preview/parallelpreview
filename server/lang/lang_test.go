package lang

import "testing"

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"zh-Hant": ZhHant, "zh-TW": ZhHant, "zh_TW": ZhHant, "zh-Hans": ZhHant, "ZH": ZhHant,
		"en": En, "en-US": En, "en_GB": En,
		"ja": Ja, "ja-JP": Ja,
		"ko": Ko, "ko-KR": Ko, "ko_KR": Ko, "KO-kr": Ko, " ko ": Ko, "ko-KR,ko;q=0.9,en;q=0.8": Ko, "ko;q=0.9": Ko,
		"vi": Vi, "vi-VN": Vi, "vi_VN": Vi, "VI-vn": Vi, "vi-VN,vi;q=0.9,en;q=0.8": Vi,
		"": "", "fr-FR": "", "kok": "", "zhx": "", "korean": "", "vie": "", "vietnamese": "",
	} {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSupportedNormalizeToThemselves(t *testing.T) {
	for _, l := range Supported {
		if Normalize(l) != l {
			t.Errorf("Normalize(%q) = %q", l, Normalize(l))
		}
	}
}

func TestOr(t *testing.T) {
	if Or("ko-KR", En) != Ko || Or("vi_VN", En) != Vi || Or("fr", En) != En || Or("", ZhHant) != ZhHant {
		t.Fatal("Or")
	}
}

func TestQuote(t *testing.T) {
	for l, want := range map[string]string{ZhHant: "「x」", Ja: "「x」", Ko: "‘x’", En: "“x”", Vi: "“x”", "": "“x”"} {
		if got := Quote(l, "x"); got != want {
			t.Errorf("Quote(%q) = %q, want %q", l, got, want)
		}
	}
}

func TestEveryLanguageHasAName(t *testing.T) {
	seen := map[string]bool{}
	for _, l := range Supported {
		if n := Name(l); n == "" || seen[n] {
			t.Errorf("Name(%q) = %q", l, n)
		} else {
			seen[n] = true
		}
	}
	if Name("fr") != Name(ZhHant) || Name("en-US") != "English" {
		t.Fatal("Name")
	}
}
