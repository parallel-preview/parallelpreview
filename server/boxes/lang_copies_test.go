package boxes

import (
	"strings"
	"testing"

	"github.com/parallel-preview/parallelpreview/server/lang"
)

// TestEveryLanguageHasCopies: every per-language copy table has an entry for each language in lang.Supported,
// no empty fields, and the same number of placeholders (%s, %d) as Traditional Chinese. When a language is added and a table is missed, this test says which.
func TestEveryLanguageHasCopies(t *testing.T) {
	verbs := func(s string) string {
		return strings.Repeat("s", strings.Count(s, "%s")) + strings.Repeat("d", strings.Count(s, "%d"))
	}
	check := func(table, language string, fields, zh []string) {
		for i, v := range fields {
			if strings.TrimSpace(v) == "" {
				t.Errorf("%s for %s: field %d is empty", table, language, i)
			}
			if verbs(v) != verbs(zh[i]) {
				t.Errorf("%s for %s: field %d has different placeholders than Traditional Chinese: %q", table, language, i, v)
			}
		}
	}
	for _, l := range lang.Supported {
		r, ok := reviewEmailCopies[l]
		zr := reviewEmailCopies[lang.ZhHant]
		if !ok {
			t.Errorf("reviewEmailCopies is missing %s", l)
		}
		check("reviewEmailCopies", l, []string{r.Subject, r.Intro, r.Open, r.How, r.More, r.Why, r.Stop, r.Signature},
			[]string{zr.Subject, zr.Intro, zr.Open, zr.How, zr.More, zr.Why, zr.Stop, zr.Signature})
		if strings.Count(r.How, "**") != strings.Count(zr.How, "**") {
			t.Errorf("reviewEmailCopies for %s has a different number of bold button names than Traditional Chinese: %q", l, r.How)
		}

		o, ok := reviewMailOffCopies[l]
		zo := reviewMailOffCopies[lang.ZhHant]
		if !ok {
			t.Errorf("reviewMailOffCopies is missing %s", l)
		}
		check("reviewMailOffCopies", l, []string{o.Title, o.Body, o.Invalid}, []string{zo.Title, zo.Body, zo.Invalid})

		n, ok := feedbackNudgeCopies[l]
		zn := feedbackNudgeCopies[lang.ZhHant]
		if !ok {
			t.Errorf("feedbackNudgeCopies is missing %s", l)
		}
		check("feedbackNudgeCopies", l, []string{n.Subject, n.Intro, n.IntroUnnamed, n.Back, n.Open, n.Why, n.Stop, n.Signature},
			[]string{zn.Subject, zn.Intro, zn.IntroUnnamed, zn.Back, zn.Open, zn.Why, zn.Stop, zn.Signature})

		c, ok := feedbackCardPrompts[l]
		zc := feedbackCardPrompts[lang.ZhHant]
		if !ok {
			t.Errorf("feedbackCardPrompts is missing %s", l)
		}
		check("feedbackCardPrompts", l, []string{c.review, c.design}, []string{zc.review, zc.design})

		if name := draftName[l]; name == "" {
			t.Errorf("draftName is missing %s", l)
		}
	}
}

func TestHowItWorksURLPerLanguage(t *testing.T) {
	seen := map[string]string{}
	for _, l := range lang.Supported {
		u := HowItWorksURL(l)
		if prev, ok := seen[u]; ok {
			t.Errorf("%s and %s link to the same page %s", l, prev, u)
		}
		seen[u] = l
	}
	for l, want := range map[string]string{
		"zh-Hant": "https://parallelpreview.com/docs/how-it-works/",
		"en":      "https://parallelpreview.com/en/docs/how-it-works/",
		"ja":      "https://parallelpreview.com/ja/docs/how-it-works/",
		"ko":      "https://parallelpreview.com/ko/docs/how-it-works/",
		"vi":      "https://parallelpreview.com/vi/docs/how-it-works/",
		"fr":      "https://parallelpreview.com/en/docs/how-it-works/",
	} {
		if got := HowItWorksURL(l); got != want {
			t.Errorf("HowItWorksURL(%q) = %s", l, got)
		}
	}
	if HowItWorksURL("") != HowItWorksURL("en") {
		t.Fatal("no language chosen should use the English page")
	}
}

func TestKoreanCopies(t *testing.T) {
	if FeedbackCardLanguage("ko-KR") != "ko" || FeedbackCardLanguage("ko_KR") != "ko" || FeedbackCardLanguage("fr") != "en" {
		t.Fatal("FeedbackCardLanguage")
	}
	if got := feedbackCardPrompt("ko-KR", FeedbackCardClaims{BoxID: "b1"}, []string{"r1"}, false); got != "‘AI에게 수정 요청’을 눌러 이 버전에 대한 피드백을 보냈어요(박스 b1, 리포트 r1)." {
		t.Fatalf("feedback card ko: %s", got)
	}
	if got := designEventSummary("ko", &Design{Topic: "예약 페이지", Version: 3}); got != "시안 ‘예약 페이지’ v3" {
		t.Fatalf("timeline ko: %s", got)
	}
	subject, body := FeedbackNudgeEmail("ko", "claude", "예약 페이지", "https://api.example.test/off", 30)
	if subject != feedbackNudgeCopies["ko"].Subject || !strings.Contains(body, "‘예약 페이지’에 보낸 피드백") || !strings.Contains(body, "30분") {
		t.Fatalf("feedback nudge email ko: %s %s", subject, body)
	}
	if page := reviewMailOffPage("ko", true, "https://app.example.test"); !strings.Contains(page, reviewMailOffCopies["ko"].Title) {
		t.Fatalf("unsubscribe page ko: %s", page)
	}
}

func TestVietnameseCopies(t *testing.T) {
	if FeedbackCardLanguage("vi-VN") != "vi" || FeedbackCardLanguage("vi_VN") != "vi" || FeedbackCardLanguage("vi") != "vi" {
		t.Fatal("FeedbackCardLanguage")
	}
	if got := feedbackCardPrompt("vi-VN", FeedbackCardClaims{BoxID: "b1"}, []string{"r1"}, false); got != "Tôi đã nhấn “Nhờ AI sửa” và gửi phản hồi về phiên bản này (box b1, báo cáo r1)." {
		t.Fatalf("feedback card vi: %s", got)
	}
	for language, want := range map[string]string{
		"vi":      "Bản phác thảo “Trang đặt lịch” v3",
		"ko":      "시안 ‘Trang đặt lịch’ v3",
		"zh-Hant": "草稿「Trang đặt lịch」v3",
		"ja":      "ラフ「Trang đặt lịch」v3",
		"en":      "Draft \"Trang đặt lịch\" v3",
		"":        "Draft “Trang đặt lịch” v3",
	} {
		if got := designEventSummary(language, &Design{Topic: "Trang đặt lịch", Version: 3}); got != want {
			t.Errorf("timeline %q: %s", language, got)
		}
	}
	subject, body := FeedbackNudgeEmail("vi", "claude", "Trang đặt lịch", "https://api.example.test/off", 30)
	if subject != feedbackNudgeCopies["vi"].Subject || !strings.Contains(body, "“Trang đặt lịch”") || !strings.Contains(body, "30 phút") {
		t.Fatalf("feedback nudge email vi: %s %s", subject, body)
	}
	if subject, body := ReviewEmail("vi", "Thử luồng thanh toán", "https://app.example.test/review/b1/r1", "https://api.example.test/off", 10); subject != reviewEmailCopies["vi"].Subject || !strings.Contains(body, "10 phút") || !strings.Contains(body, "Nhờ AI sửa") || !strings.Contains(body, "/vi/docs/how-it-works/") {
		t.Fatalf("review email vi: %s %s", subject, body)
	}
	if page := reviewMailOffPage("vi", true, "https://app.example.test"); !strings.Contains(page, reviewMailOffCopies["vi"].Title) {
		t.Fatalf("unsubscribe page vi: %s", page)
	}
}
