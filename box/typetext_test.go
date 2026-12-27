package box

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestSplitText(t *testing.T) {
	got := splitText("ab中c文😀\n")
	want := []textRun{{ascii: "ab"}, {r: '中'}, {ascii: "c"}, {r: '文'}, {r: '😀'}, {ascii: "\n"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
	if got := splitText(""); len(got) != 0 {
		t.Fatalf("empty: %+v", got)
	}
}

func TestEmptyKeycodes(t *testing.T) {
	pke := "keycode   8 =\nkeycode   9 = Escape NoSymbol Escape\nkeycode  93 =\nkeycode 154 =\nkeycode 248 =\nkeycode 255 = XF86Foo\nnonsense\n"
	if got := emptyKeycodes([]byte(pke), 2); !reflect.DeepEqual(got, []int{154, 248}) {
		t.Fatalf("last two empty: %v", got)
	}
	if got := emptyKeycodes([]byte(pke), 8); !reflect.DeepEqual(got, []int{8, 93, 154, 248}) {
		t.Fatalf("all empty: %v", got)
	}
}

// fakeTyperX records which X tools textTyper ran; -pke returns a keymap with 10 free keycodes.
type fakeTyperX struct {
	calls   []string
	pke     string
	failMap bool
}

func (f *fakeTyperX) typer() *textTyper {
	return &textTyper{
		run: func(name string, args ...string) error {
			f.calls = append(f.calls, name+" "+strings.Join(args, " "))
			if name == "xmodmap" && f.failMap {
				return errors.New("no display")
			}
			return nil
		},
		output: func(name string, args ...string) ([]byte, error) {
			f.calls = append(f.calls, name+" "+strings.Join(args, " "))
			return []byte(f.pke), nil
		},
	}
}

func fakePke() string {
	var b strings.Builder
	b.WriteString("keycode   9 = Escape\n")
	for k := 240; k <= 249; k++ {
		b.WriteString("keycode " + strconv.Itoa(k) + " =\n")
	}
	return b.String()
}

// useSlotsFile makes this test record borrowed keycodes in a temp directory and restores the path afterwards.
func useSlotsFile(t *testing.T, path string) {
	old := imeSlotsFile
	imeSlotsFile = path
	t.Cleanup(func() { imeSlotsFile = old })
}

// CJK goes one character at a time: map it to a borrowed keycode (both columns), then press it; borrowed keycodes
// rotate and are not restored. An ASCII run is one xdotool type. The borrowed keycodes are recorded in a file and
// reused after boxd restarts.
func TestTextTyperMapsThenPresses(t *testing.T) {
	useSlotsFile(t, filepath.Join(t.TempDir(), "sbx", "ime-keycodes"))
	f := &fakeTyperX{pke: fakePke()}
	ty := f.typer()
	ty.Type("hi 中文!")
	want := []string{
		"xdotool type -- hi ",
		"xmodmap -pke",
		"xmodmap -e keycode 240 = U4E2D U4E2D",
		"xdotool key U4E2D",
		"xmodmap -e keycode 241 = U6587 U6587",
		"xdotool key U6587",
		"xdotool type -- !",
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
	}
	saved, err := os.ReadFile(imeSlotsFile)
	if err != nil || strings.TrimSpace(string(saved)) != "240 241 242 243 244 245 246 247 248 249" {
		t.Fatalf("saved slots: %q %v", saved, err)
	}

	// An already-mapped character is pressed again directly, without overwriting a keycode early.
	f.calls = nil
	ty.Type("中")
	if !reflect.DeepEqual(f.calls, []string{"xdotool key U4E2D"}) {
		t.Fatalf("repeated rune should keep its mapping: %v", f.calls)
	}

	// Slots are overwritten in turn only after all 10 free ones are used.
	f.calls = nil
	ty.Type("一二三四五六七八九")
	if last := f.calls[len(f.calls)-2]; last != "xmodmap -e keycode 240 = U4E5D U4E5D" {
		t.Fatalf("11th distinct rune should reuse the first slot: %s", last)
	}

	// boxd restart: the keymap is not consulted again (borrowed keycodes are no longer empty); the recorded ones are reused
	f2 := &fakeTyperX{pke: "keycode 9 = Escape\n"}
	ty2 := f2.typer()
	ty2.Type("好")
	if f2.calls[0] != "xmodmap -e keycode 240 = U597D U597D" {
		t.Fatalf("restart should reuse saved slots: %v", f2.calls)
	}
}

// No free keycode in the keymap, or xmodmap fails: fall back to xdotool type so the character still has a chance to arrive.
func TestTextTyperFallsBack(t *testing.T) {
	useSlotsFile(t, filepath.Join(t.TempDir(), "ime-keycodes"))
	f := &fakeTyperX{pke: "keycode 9 = Escape\n"}
	f.typer().Type("中")
	if want := []string{"xmodmap -pke", "xdotool type -- 中"}; !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("no free keycode: %v", f.calls)
	}

	useSlotsFile(t, filepath.Join(t.TempDir(), "ime-keycodes"))
	f = &fakeTyperX{pke: fakePke(), failMap: true}
	f.typer().Type("中")
	if want := []string{"xmodmap -pke", "xmodmap -e keycode 240 = U4E2D U4E2D", "xdotool type -- 中"}; !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("xmodmap failed: %v", f.calls)
	}
}

func TestTextTyperDoesNotRemapRepeatedUnicodePhrase(t *testing.T) {
	useSlotsFile(t, filepath.Join(t.TempDir(), "ime-keycodes"))
	var pke strings.Builder
	for k := 230; k <= 248; k++ {
		pke.WriteString("keycode " + strconv.Itoa(k) + " =\n")
	}
	f := &fakeTyperX{pke: pke.String()}
	phrase := "中文輸入驗收🙂甲乙丙丁戊己庚辛壬癸"
	f.typer().Type(strings.Repeat(phrase, 16))
	maps, keys := 0, 0
	for _, call := range f.calls {
		if strings.HasPrefix(call, "xmodmap -e ") {
			maps++
		}
		if strings.HasPrefix(call, "xdotool key ") {
			keys++
		}
	}
	if maps != 17 || keys != 272 {
		t.Fatalf("same 17 runes should retain their keycodes: maps=%d keys=%d", maps, keys)
	}
}
