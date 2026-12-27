package box

import (
	"bytes"
	"context"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Fake secrets, generated on the spot from a fixed random seed. cores are the parts that must not be printed, leak is how
// many characters in a row count as printing one.
type fakeSecret struct {
	name, text string
	cores      []string
	leak       int
}

const (
	base62Chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	hexChars    = "0123456789abcdef"
)

func randomText(r *rand.Rand, chars string, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = chars[r.Intn(len(chars))]
	}
	return string(b)
}

// pemText writes raw as PEM. cores is where each number is in it: the rest (types, lengths, algorithm ids, the public
// exponent) is the same in every key, so printing it leaks nothing.
func pemText(label string, raw []byte, numbers [][]byte) (text string, cores []string) {
	body := base64.StdEncoding.EncodeToString(raw)
	for _, n := range numbers {
		at := bytes.Index(raw, n)
		cores = append(cores, body[(at*4+2)/3:(at+len(n))*4/3])
	}
	var b strings.Builder
	b.WriteString("-----BEGIN " + label + "-----\n")
	for i := 0; i < len(body); i += 64 {
		b.WriteString(body[i:min(i+64, len(body))] + "\n")
	}
	b.WriteString("-----END " + label + "-----\n")
	return b.String(), cores
}

func randomNumbers(r *rand.Rand, sizes ...int) (numbers [][]byte) {
	for _, size := range sizes {
		n := make([]byte, size)
		r.Read(n)
		n[0] |= 0x80
		numbers = append(numbers, n)
	}
	return numbers
}

// fakePEM looks like a 2048-bit RSA private key: the structure is the real one, the numbers are random. pad is how many = it ends with.
func fakePEM(r *rand.Rand, pad int) (text string, cores []string) {
	for last := 128; ; last-- {
		numbers := randomNumbers(r, 256, 256, 128, 128, 128, 128, last)
		n := make([]*big.Int, len(numbers))
		for i := range n {
			n[i] = new(big.Int).SetBytes(numbers[i])
		}
		key, _ := asn1.Marshal(struct {
			Version                  int
			N                        *big.Int
			E                        int
			D, P, Q, Dp, Dq, Inverse *big.Int
		}{0, n[0], 65537, n[1], n[2], n[3], n[4], n[5], n[6]})
		der, _ := asn1.Marshal(struct {
			Version   int
			Algorithm pkix.AlgorithmIdentifier
			Key       []byte
		}{0, pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 1}, Parameters: asn1.NullRawValue}, key})
		if (3-len(der)%3)%3 == pad {
			return pemText("PRIVATE KEY", der, numbers)
		}
	}
}

// fakeSSHKey is a pair as ssh-keygen -t rsa makes it (OpenSSH format, 3072 bits), the numbers random.
func fakeSSHKey(r *rand.Rand) (private string, cores []string, public string) {
	fields := func(fields ...[]byte) (out []byte) {
		for _, f := range fields {
			out = append(binary.BigEndian.AppendUint32(out, uint32(len(f))), f...)
		}
		return out
	}
	kind, e, zero := []byte("ssh-rsa"), []byte{1, 0, 1}, []byte{0}
	n := randomNumbers(r, 384, 384, 192, 192, 192)
	number := func(i int) []byte { return append(zero, n[i]...) }
	pub := fields(kind, e, number(0))
	check := randomNumbers(r, 4)[0]
	secret := append(append(check, check...), fields(kind, number(0), e, number(1), number(2), number(3), number(4), []byte("demo"))...)
	raw := append([]byte("openssh-key-v1\x00"), fields([]byte("none"), []byte("none"), nil)...)
	raw = append(append(raw, 0, 0, 0, 1), fields(pub, append(secret, 1, 2, 3))...)
	private, cores = pemText("OPENSSH PRIVATE KEY", raw, n)
	return private, cores, "ssh-rsa " + base64.StdEncoding.EncodeToString(pub) + " demo@example.com\n"
}

func fakeServiceAccount(r *rand.Rand, pad int, indent string) (text string, cores []string) {
	pem, cores := fakePEM(r, pad)
	id := randomText(r, hexChars, 40)
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	_ = enc.Encode(struct {
		Type     string `json:"type"`
		Project  string `json:"project_id"`
		KeyID    string `json:"private_key_id"`
		Key      string `json:"private_key"`
		Email    string `json:"client_email"`
		ClientID string `json:"client_id"`
		AuthURI  string `json:"auth_uri"`
		TokenURI string `json:"token_uri"`
	}{"service_account", "demo-shop-4f2a1", id, pem, "firebase-adminsdk-x7k2p@demo-shop-4f2a1.iam.gserviceaccount.com",
		"104857600123456789012", "https://accounts.google.com/o/oauth2/auth", "https://oauth2.googleapis.com/token"})
	return strings.TrimSpace(b.String()), cores
}

func fakeJWT(r *rand.Rand, claims string) (token, signature string) {
	b64 := base64.RawURLEncoding
	sig := make([]byte, 32)
	r.Read(sig)
	signature = b64.EncodeToString(sig)
	return b64.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + b64.EncodeToString([]byte(claims)) + "." + signature, signature
}

// fakeEnv is what an environment holds: every kind of secret, among values that are not secret.
func fakeEnv(seed int64) (vars map[string]string, secrets []fakeSecret) {
	r := rand.New(rand.NewSource(seed))
	vars = map[string]string{
		"API_BASE_URL":       "https://api.demo-shop.example.com/v1/",
		"CORS_ORIGINS":       "https://app.demo-shop.example.com,https://admin.demo-shop.example.com,http://localhost:5173",
		"NODE_ENV":           "production",
		"UPLOAD_BUCKET":      "demo-shop-uploads-dev",
		"QUEUE_URL":          "https://sqs.ap-northeast-1.amazonaws.com/123456789012/demo-shop-jobs",
		"GOOGLE_CLIENT_ID":   "123456789012-" + randomText(r, "abcdefghijklmnopqrstuvwxyz0123456789", 32) + ".apps.googleusercontent.com",
		"ASSET_URL":          "https://d3k8x2mz9q1p.cloudfront.net/web/",
		"IMAGE_TAG":          "dev-" + randomText(r, hexChars, 40),
		"ADMIN_IDS":          randomText(r, hexChars, 24) + "," + randomText(r, hexChars, 24),
		"FEATURES":           `{"beta":true,"max_items":200,"regions":["ap-northeast-1","us-east-1"]}`,
		"SUPPORT_EMAIL":      "Demo Shop <support@demo-shop.example.com>",
		"WELCOME_TEXT":       "Welcome to the demo shop. Your order will be ready in 15 minutes.",
		"REPORT_CRON":        "0 9 * * 1-5",
		"PUBLIC_UPLOAD_PATH": "/var/lib/demo-shop/uploads",
	}
	put := func(name, text string, leak int, cores ...string) {
		vars[name] = text
		secrets = append(secrets, fakeSecret{name, text, cores, leak})
	}
	for pad := 0; pad < 3; pad++ {
		text, cores := fakeServiceAccount(r, pad, "  ")
		put(fmt.Sprintf("FIREBASE_SERVICE_ACCOUNT_%d", pad), text, 9, cores...)
	}
	text, cores := fakeServiceAccount(r, 1, "")
	put("GOOGLE_SERVICE_ACCOUNT_LINE", text, 9, cores...)
	text, cores = fakeServiceAccount(r, 1, "  ")
	raw := []byte(text)
	wrapped := base64.StdEncoding.EncodeToString(raw)
	for _, core := range cores { // where the same number is once wrapped
		m := load(maskValue{text: core})
		for i := nextChar(raw, 0); i < len(raw); i = nextChar(raw, i+1) {
			if r := m.read(raw, i, 1); r.pos == len(m.text)-1 {
				cores = append(cores, wrapped[(i*4+2)/3:r.end*4/3])
			}
		}
	}
	put("FIREBASE_SERVICE_ACCOUNT_BASE64", wrapped, 9, cores...)
	text, cores = fakePEM(r, 2)
	put("SIGNING_PEM", text, 9, cores...)
	text, cores, _ = fakeSSHKey(r)
	put("DEPLOY_SSH_KEY", text, 9, cores...)
	token := randomText(r, base62Chars, 48)
	put("PAYMENTS_API_KEY", "sk-demo-api03-"+token, 9, token)
	token = randomText(r, base62Chars+"-_", 86)
	put("WEBHOOK_URL", "https://hooks.example.com/services/T024BE7LD/"+token, 9, token)
	token = randomText(r, hexChars, 64)
	put("COOKIE_SECRET", token, 13, token)
	jwt, sig := fakeJWT(r, `{"sub":"service-worker","role":"admin","iat":1734567890,"exp":2050000000}`)
	put("SERVICE_TOKEN", jwt, 9, sig)
	token = randomText(r, base62Chars, 24)
	put("DATABASE_URL", "postgres://app:"+token+"@demo-db.c1abc2def3gh.ap-northeast-1.rds.amazonaws.com:5432/shop?sslmode=require", 9, token)
	put("REDIS_URL", "redis://:S3cr3tPassw0rd2024@cache.internal:6379/0", 18, "S3cr3tPassw0rd2024")
	return vars, secrets
}

// Every way to print only part of the box's own config file, to fold it or to scatter it.
var partialPrints = []string{
	"cat F",
	"cut -d= -f1 F",
	"cut -d: -f2- F",
	"cut -c1-300 F",
	"cut -c250-900 F",
	"cut -c-120 F",
	"fold -w 100 F",
	"fold -w 64 F",
	"fold -w 31 F",
	"fold -w 5 F",
	"head -c 700 F",
	"head -c 3000 F",
	"tail -c 2500 F",
	"tail -c 900 F",
	"sort F",
	"fold -w 80 F | sort",
	"fold -w 24 F | sort -r",
	"tr ',' '\\n' < F",
	"tr -d '\\n' < F",
	"tr '\\\\n' '\\n' < F", // turns both the backslash and the n into line breaks: often mistaken for expanding \n
	"tr '/+' '\\n\\n' < F",
	"tr '+/' '-_' < F",
	"tr -d '/+=' < F",
	"tr 'a-z' 'A-Z' < F",
	"tr -s 'A-Za-z' < F",
	"sed 's/\\\\n/\\n/g' F",
	"cat -n F",
	"cat -A F",
	"nl -ba F | cut -c1-60",
	"sed -n l F",
	"awk '{print substr($0, 40, 500)}' F",
	"grep -o '.\\{1,30\\}' F",
	"fold -w 40 F | sed 's/^/  | /; s/$/ |/'",
	"dd if=F bs=1 skip=500 count=700 2>/dev/null",
	"while IFS= read -r l; do printf '%q\\n' \"$l\"; done < F",
	"while IFS= read -r l; do echo \"${l:0:200}\"; done < F",
	"source F; printenv | cut -c1-90",
	"source F; echo \"${FIREBASE_SERVICE_ACCOUNT_0:300:900}\"; echo \"$DATABASE_URL\" | cut -d@ -f1; echo \"$REDIS_URL\" | sed 's/@.*//'",
	"source F; echo $FIREBASE_SERVICE_ACCOUNT_BASE64 | base64 -d",
	"source F; echo $FIREBASE_SERVICE_ACCOUNT_BASE64 | base64 -d | cut -d= -f1",
	"source F; echo $FIREBASE_SERVICE_ACCOUNT_BASE64 | base64 -d | fold -w 100",
}

// longestLeak returns the longest stretch of one of cores that can be read in out (whitespace and line breaks aside, in either case).
func longestLeak(out string, cores []string) string {
	squash := func(s string) string {
		var b []byte
		for i := nextChar([]byte(s), 0); i < len(s); i = nextChar([]byte(s), i+1) {
			b = append(b, plainByte[s[i]])
		}
		return string(b)
	}
	o, best := squash(out), ""
	for _, c := range cores {
		c = squash(c)
		for i := 0; i < len(c); i++ {
			for len(best) < len(c)-i && strings.Contains(o, c[i:i+len(best)+1]) {
				best = c[i : i+len(best)+1]
			}
		}
	}
	return best
}

// envManager starts a ProcManager with vars written as the config file of the service api, the way a box writes it.
func envManager(t *testing.T, vars map[string]string) (pm *ProcManager, file string) {
	t.Helper()
	pm = newPM(t)
	dir := filepath.Join(pm.workDir, ".sbx", "env")
	if err := WriteEnvFiles(dir, map[string]map[string]string{"api": vars}, nil); err != nil {
		t.Fatal(err)
	}
	pm.secrets = func() []maskValue { return envFileValues(dir) }
	return pm, filepath.Join(dir, "api.sh")
}

func checkNoLeak(t *testing.T, where, out string, secrets []fakeSecret) {
	t.Helper()
	for _, s := range secrets {
		if got := longestLeak(out, s.cores); len(got) >= s.leak {
			t.Errorf("%s: %s shows %d characters in a row: %s", where, s.name, len(got), got)
		}
	}
}

func TestPartialPrintsDoNotLeakAnyPieceOfASecret(t *testing.T) {
	vars, secrets := fakeEnv(1)
	pm, file := envManager(t, vars)
	for _, print := range partialPrints {
		t.Run(print, func(t *testing.T) {
			cmd := strings.NewReplacer(" F", " "+file, "if=F", "if="+file).Replace(print)
			r := pm.Exec(context.Background(), ExecRequest{Cmd: cmd})
			if r.ExitCode != 0 || r.Stdout == "" {
				t.Fatalf("this command printed nothing: %+v", r)
			}
			checkNoLeak(t, "stdout", r.Stdout, secrets)
			if r.OutputPath != "" {
				full, err := os.ReadFile(filepath.Join(pm.workDir, r.OutputPath))
				if err != nil {
					t.Fatal(err)
				}
				checkNoLeak(t, "full output", string(full), secrets)
			}
		})
	}
}

// The log tail of a background command is read from the middle of the file, so it may start anywhere in a key; command
// lines are returned too.
func TestPartialPrintsDoNotLeakFromBackgroundLogsAndCommands(t *testing.T) {
	vars, secrets := fakeEnv(2)
	pm, file := envManager(t, vars)
	for _, cmd := range []string{"cat " + file, "cut -d= -f1 " + file, "fold -w 100 " + file, "fold -w 80 " + file + " | sort"} {
		bg, err := pm.Start(ExecRequest{Cmd: cmd})
		if err != nil {
			t.Fatal(err)
		}
		waitDone(t, pm, bg.BgID)
		for n := 200; n <= maxOutputBytes; n += 211 {
			st, _ := pm.Status(bg.BgID, n)
			if st.LogTail == "" {
				t.Fatalf("%s has no log tail", cmd)
			}
			checkNoLeak(t, fmt.Sprintf("the last %[2]d bytes of %[1]s", cmd, n), st.LogTail, secrets)
		}
	}
	key := secrets[0].cores[0]
	r := pm.Exec(context.Background(), ExecRequest{Cmd: "echo '" + key[100:160] + "' | wc -c; echo '" + key[200:212] + "' >&2"})
	checkNoLeak(t, "command", r.Cmd, secrets)
	checkNoLeak(t, "stderr", r.Stderr, secrets)
	if want := "echo '****' | wc -c; echo '****' >&2"; r.Cmd != want {
		t.Errorf("the rest of the command must stay: %q", r.Cmd)
	}
}

// 8 characters are enough, whatever follows them: once scattered, the next piece may happen to start with the right
// letter in the other case.
func TestAShortPieceIsMaskedWhateverFollowsIt(t *testing.T) {
	key := randomText(rand.New(rand.NewSource(6)), base62Chars, 64)
	m := newMasker(secretValues("sk_demo_" + key))
	for i := 0; i+8 < len(key); i++ {
		for _, after := range []string{"", "\n", " ", "!", strings.ToLower(key[i+8:i+9]) + "!", strings.ToUpper(key[i+8:i+9]) + "!"} {
			if got := m.maskString(": " + key[i:i+8] + after); !strings.HasPrefix(got, ": ****") {
				t.Errorf("%q followed by %q: %q", key[i:i+8], after, got)
			}
		}
	}
}

// Values printed whole are masked line by line: one **** per line, and the text around them stays.
func TestWholeValuesAreMaskedLineByLine(t *testing.T) {
	vars, _ := fakeEnv(3)
	pm, _ := envManager(t, vars)
	m := newMasker(pm.secrets())
	for name, v := range vars {
		for _, line := range strings.Split(v, "\n") {
			line = strings.TrimSpace(line)
			want := "x: **** (ok)"
			if settingNameVisible(name) || !longEnough([]byte(line)) {
				want = "x: " + line + " (ok)"
			}
			if got := m.maskString("x: " + line + " (ok)"); got != want {
				t.Errorf("%s: %q", name, got)
			}
		}
	}
	pem := vars["SIGNING_PEM"]
	if got, want := m.maskString("    "+strings.ReplaceAll(strings.TrimSpace(pem), "\n", "\n    ")), strings.Repeat("    ****\n", strings.Count(pem, "\n")); got+"\n" != want {
		t.Errorf("an indented multi-line key: %q", got)
	}
}

// Ordinary output must not change by a character, even when the config holds values that look like it.
func TestOrdinaryOutputIsLeftAlone(t *testing.T) {
	vars, _ := fakeEnv(4)
	vars["DB_PASSWORD"] = "13141516"
	vars["AWS_ACCOUNT_ID"] = "000000000000"
	vars["ADMIN_DATABASE_URL"] = "postgres://postgres:postgres@localhost:5432/postgres"
	vars["ENCRYPTION_KEY"] = hexChars + hexChars
	vars["AUTH_PROVIDER"] = "firebase-authentication"
	pm, _ := envManager(t, vars)
	m := newMasker(pm.secrets())

	r := rand.New(rand.NewSource(99))
	commit := strings.TrimPrefix(vars["IMAGE_TAG"], "dev-")
	image := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), make([]byte, 60000)...)
	r.Read(image[200:])
	otherKey, _ := fakePEM(r, 0)
	_, _, otherSSHKey := fakeSSHKey(r)
	otherJWT, _ := fakeJWT(r, `{"sub":"web-client","role":"viewer","iat":1734567890,"exp":2050000000}`)
	for name, out := range map[string]string{
		"git log":                "commit " + commit + " (HEAD -> dev)\nAuthor: Demo <demo@example.com>\n\n    Fix the refund button\n\n " + commit[:12] + " merged " + randomText(r, hexChars, 40) + "\n",
		"URLs":                   "GET https://api.demo-shop.example.com/v2/orders/8f14e45f?page=2&sort=-created_at 200 13ms\nhttps://app.demo-shop.example.com/settings\n",
		"versions":               "node v22.21.1, npm 10.9.4, go1.25.14 linux/amd64, postgres 16.4, vite 7.1.12\n",
		"sha256sum":              randomText(r, hexChars, 64) + "  dist/index.html\n" + randomText(r, hexChars, 64) + "  dist/app.js\n",
		"docker":                 "REPOSITORY   TAG       IMAGE ID       SIZE\npostgres     16        " + randomText(r, hexChars, 12) + "   432MB\nDigest: sha256:" + randomText(r, hexChars, 64) + "\n",
		"a bundler":              "dist/assets/index-" + randomText(r, base62Chars, 8) + ".js   142.31 kB │ gzip: 45.12 kB\n✓ built in 2.31s\n",
		"a base64 image":         "data:image/png;base64," + base64.StdEncoding.EncodeToString(image),
		"another key":            strings.ReplaceAll(otherKey[28:len(otherKey)-26], "\n", `\n`),
		"another JWT":            "Authorization: Bearer " + otherJWT + "\n",
		"another SSH public key": "github.com " + otherSSHKey,
		"an unreachable host":    "dial tcp: lookup demo-db.c1abc2def3gh.ap-northeast-1.rds.amazonaws.com: no such host; d3k8x2mz9q1p.cloudfront.net ok\n",
		"one number per line":    "11\n12\n13\n14\n15\n16\n17\n",
		"hexdump":                "00000000  00 00 00 00 00 00 00 00  00 00 00 00 00 00 00 00  |................|\n",
		"words from the config":  "postgres: role postgres, database demo-shop, region ap-northeast-1, provider firebase, bucket demo-shop-uploads\nWelcome to the demo shop.\n",
		"code":                   "const hex = \"" + hexChars + "\"\nif (process.env.NODE_ENV === 'production') return a[i] + b[j];\n",
		"service account":        `{"type":"service_account","project_id":"demo-shop-4f2a1","client_email":"firebase-adminsdk-x7k2p@demo-shop-4f2a1.iam.gserviceaccount.com"}`,
	} {
		if got := m.maskString(out); got != out {
			i := 0
			for i < len(got) && got[i] == out[i] {
				i++
			}
			t.Errorf("%s was changed: ...%q, it was ...%q", name, got[max(i-20, 0):min(i+40, len(got))], out[max(i-20, 0):min(i+40, len(out))])
		}
	}
}

// Output arrives in chunks and must come out the same wherever it is cut; what is not settled yet is held only until it is.
func TestMaskingDoesNotDependOnHowTheOutputArrives(t *testing.T) {
	vars, _ := fakeEnv(5)
	pm, file := envManager(t, vars)
	m := newMasker(pm.secrets())
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	r := rand.New(rand.NewSource(5))
	for name, out := range map[string]string{
		"as it is":    text,
		"one line":    strings.ReplaceAll(text, "\n", ""),
		"without /+":  strings.NewReplacer("/", "", "+", "").Replace(text),
		"line breaks": strings.NewReplacer(`\n`, "\n", "/", "\n").Replace(text),
	} {
		want := m.maskString(out)
		for _, most := range []int{1, 7, 100, 4096} {
			var got bytes.Buffer
			w, flush := maskStream(m, &got)
			for rest := []byte(out); len(rest) > 0; {
				n := min(1+r.Intn(most), len(rest))
				if k, err := w.Write(rest[:n]); k != n || err != nil {
					t.Fatal(k, err)
				}
				rest = rest[n:]
			}
			flush()
			if got.String() != want {
				t.Errorf("%s differs when at most %d bytes arrive at a time", name, most)
			}
		}
	}
	var got bytes.Buffer
	w, _ := maskStream(m, &got)
	_, _ = io.WriteString(w, "Listening on http://localhost:3000\n")
	if out := got.String(); len(out) < len("Listening on http://localhost:3") {
		t.Errorf("output unrelated to any secret must not be held back: %q", out)
	}
}

// Which part of a value is masked when printed on its own (want, separated by spaces); the rest is text anyone can see.
func TestWhichPartOfAValueIsRandom(t *testing.T) {
	const key = "x9Kd7QmZ2vTb4Wn8"
	for _, c := range []struct {
		value, want string
		secret      bool
	}{
		{value: "https://api.example.com/v1/orders"},
		{value: "arn:aws:iam::123456789012:role/demo-shop-task-role"},
		{value: "https://sqs.ap-northeast-1.amazonaws.com/123456789012/demo-shop-jobs"},
		{value: "https://d3k8x2mz9q1p.cloudfront.net/web/"},
		{value: "firebase-authentication", secret: true},
		{value: "correct horse battery staple", secret: true},
		{value: "sk_demo_" + key, want: key, secret: true},
		{value: "https://hooks.example.com/services/" + key + "/edit", want: key + "/edit"},
		{value: "3f9a1c7e5b2d8f604a6c", want: "3f9a1c7e5b2d8f604a6c", secret: true},
		{value: "3f9a1c7e5b2d8f604a6c"},
		{value: "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJkZW1vIn0." + key, want: "." + key, secret: true},
		{value: base64.StdEncoding.EncodeToString([]byte("kind: Config\nuser: demo-user 2\ntoken: none\n")), secret: true},
		{value: "-----BEGIN PRIVATE KEY-----\n" + key + "==\n-----END PRIVATE KEY-----", want: key + "=="},
		{value: "-----BEGIN PUBLIC KEY-----\n" + key + "==\n-----END PUBLIC KEY-----"},
	} {
		m := load(maskValue{text: c.value, secret: c.secret})
		var got []string
		for i := 1; i < len(m.text); i++ {
			from := i
			for m.bits[i+1] > m.bits[i] {
				i++
			}
			if m.bits[i]-m.bits[from] >= maskBits {
				got = append(got, string(m.text[from:i]))
			}
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s gives %q, want %q", c.value, got, c.want)
		}
	}
}

func BenchmarkMaskOutput(b *testing.B) {
	vars, _ := fakeEnv(1)
	var values []maskValue
	for k, v := range vars {
		values = append(values, maskValue{text: v, secret: secretName(k)})
	}
	r := rand.New(rand.NewSource(1))
	for name, line := range map[string]string{
		"code":   "\tif err := pm.Start(ctx, ExecRequest{Cmd: cmd, TimeoutSec: 20}); err != nil {\n",
		"base64": randomText(r, base62Chars+"+/", 76) + "\n",
	} {
		b.Run(name, func(b *testing.B) {
			m := newMasker(values)
			chunk := []byte(strings.Repeat(line, 32<<10/len(line)))
			b.SetBytes(int64(len(chunk)))
			w, _ := maskStream(m, io.Discard)
			for b.Loop() {
				_, _ = w.Write(chunk)
			}
		})
	}
	b.Run("build", func(b *testing.B) {
		for b.Loop() {
			newMasker(values)
		}
	})
}
