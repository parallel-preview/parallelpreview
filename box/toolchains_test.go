package box

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testCatalog = `{
  "java-17": {"summary": "JDK 17", "env": {"JAVA_HOME": "/opt/java/17"}, "path": ["/opt/java/17/bin"]},
  "java-21": {"summary": "JDK 21", "env": {"JAVA_HOME": "/opt/java/21"}, "path": ["/opt/java/21/bin"]},
  "android": {"summary": "Android SDK", "env": {"ANDROID_HOME": "/opt/android-sdk"}, "path": ["/opt/android-sdk/platform-tools", "/opt/gradle/bin"], "implies": ["java-21"]},
  "rust": {"summary": "Rust", "env": {"CARGO_HOME": "/opt/rust/cargo"}, "path": ["/opt/rust/cargo/bin"]},
  "flutter": {"summary": "Flutter", "env": {}, "path": ["/opt/flutter/bin"], "implies": ["android"]}
}`

func writeCatalog(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "toolchains.json")
	if err := os.WriteFile(p, []byte(testCatalog), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestResolveToolchainsUnknown(t *testing.T) {
	cat, _ := loadToolchainCatalog(writeCatalog(t))
	_, err := resolveToolchains([]string{"java-21", "cobol"}, cat)
	if err == nil || !strings.Contains(err.Error(), "cobol") {
		t.Fatalf("an unknown toolchain should fail and list valid values, got: %v", err)
	}
	if !strings.Contains(err.Error(), "java-21") { // the error should list the choices
		t.Fatalf("the error should list available toolchains: %v", err)
	}
}

// go, node and python are already on PATH: passing them out of habit must not fail the box start; they are skipped.
func TestResolveToolchainsSkipsAlwaysOnLanguages(t *testing.T) {
	cat, _ := loadToolchainCatalog(writeCatalog(t))
	got, err := resolveToolchains([]string{"go", "Node", "rust", "python"}, cat)
	if err != nil {
		t.Fatalf("go, node and python should not fail: %v", err)
	}
	if strings.Join(got, ",") != "rust" {
		t.Fatalf("only rust should remain, got %v", got)
	}
	got, err = resolveToolchains([]string{"go"}, cat)
	if err != nil || len(got) != 0 {
		t.Fatalf("with only go nothing should be enabled: %v %v", got, err)
	}
	if _, err := resolveToolchains([]string{"cobol"}, cat); err == nil || !strings.Contains(err.Error(), "always on PATH") {
		t.Fatalf("the unknown-toolchain error should say which languages are always available: %v", err)
	}
}

func TestResolveToolchainsImpliesJava(t *testing.T) {
	cat, _ := loadToolchainCatalog(writeCatalog(t))
	// android implies java-21
	got, err := resolveToolchains([]string{"android"}, cat)
	if err != nil {
		t.Fatal(err)
	}
	if !hasJava(got) || !contains(got, "java-21") {
		t.Fatalf("android should bring in java-21, got %v", got)
	}
	// explicit java-17 + android: java-17 wins and the implied java-21 is not added
	got, _ = resolveToolchains([]string{"java-17", "android"}, cat)
	if contains(got, "java-21") {
		t.Fatalf("with explicit java-17 the implied java-21 should not be added, got %v", got)
	}
	if !contains(got, "java-17") || !contains(got, "android") {
		t.Fatalf("should have both java-17 and android, got %v", got)
	}
}

// flutter implies android, which implies java-21: expansion must go all the way, or Gradle cannot find java (JAVA_HOME unset with only flutter selected).
func TestResolveToolchainsImpliesTransitively(t *testing.T) {
	cat, _ := loadToolchainCatalog(writeCatalog(t))
	got, err := resolveToolchains([]string{"flutter"}, cat)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "flutter,android,java-21" {
		t.Fatalf("flutter should bring in android and java-21, got %v", got)
	}
	got, _ = resolveToolchains([]string{"flutter", "java-17"}, cat)
	if contains(got, "java-21") || !contains(got, "java-17") || !contains(got, "android") {
		t.Fatalf("with explicit java-17 the transitive layer should not add java-21 either, got %v", got)
	}
}

func TestBuildToolchainProfile(t *testing.T) {
	cat, _ := loadToolchainCatalog(writeCatalog(t))
	final, _ := resolveToolchains([]string{"java-17", "android"}, cat)
	body := buildToolchainProfile(final, cat)
	// the explicit java-17 wins: JAVA_HOME is 17 and appears only once
	if !strings.Contains(body, "export JAVA_HOME='/opt/java/17'") {
		t.Fatalf("JAVA_HOME should be java-17:\n%s", body)
	}
	if strings.Count(body, "JAVA_HOME=") != 1 {
		t.Fatalf("JAVA_HOME should appear only once:\n%s", body)
	}
	if !strings.Contains(body, "ANDROID_HOME='/opt/android-sdk'") {
		t.Fatalf("ANDROID_HOME missing:\n%s", body)
	}
	// PATH is prepended and ends with $PATH; java-17's bin is there (explicit first), java-21's bin is not
	if !strings.Contains(body, `:"$PATH"`) {
		t.Fatalf("PATH should be prepended before $PATH:\n%s", body)
	}
	if !strings.Contains(body, "/opt/java/17/bin") || strings.Contains(body, "/opt/java/21/bin") {
		t.Fatalf("PATH should use java-17's bin and not java-21's:\n%s", body)
	}
}

func TestApplyToolchainsWritesAndClears(t *testing.T) {
	catalog := writeCatalog(t)
	profile := filepath.Join(t.TempDir(), "psbx-toolchains.sh")
	if err := applyToolchains([]string{"rust"}, catalog, profile); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(profile)
	if err != nil || !strings.Contains(string(b), "CARGO_HOME='/opt/rust/cargo'") {
		t.Fatalf("should write the rust profile: %v %s", err, b)
	}
	// an empty selection removes the file
	if err := applyToolchains(nil, catalog, profile); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatalf("with no toolchain selected the profile should be removed")
	}
}

func contains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}
