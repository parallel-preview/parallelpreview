#!/bin/bash
# Rebuilds psbx-ime.apk. Run it in a box that has the Android SDK (/opt/android-sdk, JDK 17).
#   PATH=/opt/java/17/bin:$PATH bash box/androidime/build.sh
# The output is committed to the repo and embedded in boxd with go:embed, so no SDK is needed at run time.
# The signing key is generated on every build and never committed: each emulator lease starts fresh, so
# "signature differs, cannot reinstall over it" does not come up; if it does, boxd uninstalls first.
set -euo pipefail
cd "$(dirname "$0")"
SDK=${ANDROID_HOME:-/opt/android-sdk}
BT=$(ls -d "$SDK"/build-tools/* | sort -V | tail -1)
JAR=$(ls -d "$SDK"/platforms/android-*/android.jar | sort -V | tail -1)
VERSION_CODE=${VERSION_CODE:-1}
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT
mkdir -p "$t/res" "$t/classes" "$t/dex"
"$BT/aapt2" compile --dir res -o "$t/res"
"$BT/aapt2" link -I "$JAR" --manifest AndroidManifest.xml \
  --min-sdk-version 24 --target-sdk-version 34 \
  --version-code "$VERSION_CODE" --version-name "$VERSION_CODE" \
  -o "$t/base.apk" "$t"/res/*.flat
javac -source 8 -target 8 -Xlint:-options -bootclasspath "$JAR" -d "$t/classes" \
  $(find src -name '*.java')
"$BT/d8" --release --min-api 24 --lib "$JAR" --output "$t/dex" $(find "$t/classes" -name '*.class')
cp "$t/base.apk" "$t/unsigned.apk"
python3 - "$t/unsigned.apk" "$t/dex/classes.dex" <<'PY'
import sys, zipfile
with zipfile.ZipFile(sys.argv[1], "a", zipfile.ZIP_DEFLATED) as z:
    z.write(sys.argv[2], "classes.dex")
PY
"$BT/zipalign" -f -p 4 "$t/unsigned.apk" "$t/aligned.apk"
keytool -genkeypair -keystore "$t/k.jks" -storepass psbxbuild -keypass psbxbuild \
  -alias psbx -keyalg RSA -keysize 2048 -validity 10000 -dname "CN=PSBX Input" >/dev/null 2>&1
"$BT/apksigner" sign --ks "$t/k.jks" --ks-pass pass:psbxbuild --ks-key-alias psbx \
  --out psbx-ime.apk "$t/aligned.apk"
rm -f psbx-ime.apk.idsig
sha256sum psbx-ime.apk
