#!/usr/bin/env bash
# Builds the package of this system in client/dist.
#   packaging/build.sh 0.2.0
# macOS: SIGN_IDENTITY ("Developer ID Application: …") signs, NOTARY_PROFILE
#   (made with notarytool store-credentials) notarizes; without them the app
#   is signed for this computer only.
# Windows: SIGNTOOL_ARGS, for example "/n Botless /tr http://… /td sha256".
# On Linux, PACKAGE=windows builds the Windows installer with MinGW and NSIS.
set -euo pipefail
version="${1:?version, for example 0.2.0}"
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "version must be like 1.2.3" >&2; exit 1; }
cd "$(dirname "$0")/.."
root="$PWD" dist="$PWD/dist"
work="$(mktemp -d)"
trap 'rm -rf "${work:?}"' EXIT
mkdir -p "$dist"
flags="-s -w -X botless/client/internal/app.Version=$version"
sherpa() { go list -m -f '{{.Dir}}' "github.com/k2-fsa/sherpa-onnx-go-$1"; }
go mod download
packaging/licenses.sh >"$work/LICENZE.txt"

case "${PACKAGE:-$(uname -s)}" in
Darwin)
  app="$work/Botless.app"
  mkdir -p "$app/Contents/"{MacOS,Helpers,Frameworks,Resources}
  native/macos/build.sh
  native/helpers.sh "$app/Contents/Helpers"
  libs="$(sherpa macos)/lib"
  for arch in arm64:aarch64 amd64:x86_64; do
    a="${arch%%:*}" t="${arch##*:}-apple-darwin"
    clang="clang -arch ${a/amd64/x86_64}"
    for p in app:. cli:./cmd/botless; do
      out="$work/$a-${p%%:*}"
      GOOS=darwin GOARCH=$a CGO_ENABLED=1 CC="$clang" CXX="${clang/clang/clang++}" MACOSX_DEPLOYMENT_TARGET=14.2 \
        go build -trimpath -tags production -ldflags "$flags" -o "$out" "${p#*:}"
      # The libraries travel in the app, not in the cache of Go.
      install_name_tool -delete_rpath "$libs/$t" "$out" || true
      install_name_tool -add_rpath @executable_path/../Frameworks "$out"
    done
  done
  lipo -create "$work"/{arm64,amd64}-app -output "$app/Contents/MacOS/Botless"
  # Not next to the app: the disk does not tell Botless from botless.
  lipo -create "$work"/{arm64,amd64}-cli -output "$app/Contents/Helpers/botless"
  for l in libsherpa-onnx-c-api libonnxruntime; do
    lipo -create "$libs/aarch64-apple-darwin/$l.dylib" "$libs/x86_64-apple-darwin/$l.dylib" -output "$app/Contents/Frameworks/$l.dylib"
  done
  chmod -R u+w "$app"
  sed "s/@VERSION@/$version/" packaging/macos/Info.plist >"$app/Contents/Info.plist"
  mkdir "$work/Botless.iconset"
  for n in 16 32 128 256 512; do
    sips -z $n $n packaging/macos/icon.png --out "$work/Botless.iconset/icon_${n}x$n.png" >/dev/null
    sips -z $((n * 2)) $((n * 2)) packaging/macos/icon.png --out "$work/Botless.iconset/icon_${n}x$n@2x.png" >/dev/null
  done
  iconutil -c icns "$work/Botless.iconset" -o "$app/Contents/Resources/Botless.icns"
  cp "$work/LICENZE.txt" "$app/Contents/Resources/"
  sign=(codesign --force --options runtime --timestamp --sign "${SIGN_IDENTITY:-}")
  ent=packaging/macos/entitlements.plist
  if [[ -z ${SIGN_IDENTITY:-} ]]; then
    # Signed for this computer: the libraries have no common team to check.
    sign=(codesign --force --sign -)
  fi
  "${sign[@]}" "$app"/Contents/Frameworks/*.dylib "$app"/Contents/Helpers/*
  "${sign[@]}" --entitlements "$ent" "$app"
  codesign --verify --strict --deep "$app"
  ln -s /Applications "$work/Applications"
  mkdir "$work/dmg" && mv "$app" "$work/Applications" "$work/dmg/"
  out="$dist/Botless-$version.dmg"
  hdiutil create -quiet -volname Botless -srcfolder "$work/dmg" -format UDZO -ov "$out"
  if [[ -n ${SIGN_IDENTITY:-} ]]; then codesign --timestamp --sign "$SIGN_IDENTITY" "$out"; fi
  if [[ -n ${NOTARY_PROFILE:-} ]]; then
    xcrun notarytool submit "$out" --keychain-profile "$NOTARY_PROFILE" --wait
    xcrun stapler staple "$out"
  fi
  ;;
Linux)
  arch="$(go env GOARCH)"
  case $arch in amd64) t=x86_64 ;; arm64) t=aarch64 ;; esac
  d="$work/deb" opt="$work/deb/opt/botless"
  mkdir -p "$opt" "$d/DEBIAN" "$d/usr/bin" "$d/usr/share/applications" "$d/usr/share/icons/hicolor/256x256/apps" "$d/usr/share/doc/botless"
  go build -trimpath -tags production -ldflags "$flags" -o "$opt/Botless" .
  go build -trimpath -ldflags "$flags" -o "$opt/botless" ./cmd/botless
  cp "$(sherpa linux)/lib/$t-unknown-linux-gnu/"lib{sherpa-onnx-c-api,onnxruntime}.so "$opt/"
  chmod u+w "$opt"/*.so
  patchelf --set-rpath '$ORIGIN' "$opt/Botless" "$opt/botless" "$opt/libsherpa-onnx-c-api.so"
  native/helpers.sh "$opt"
  ln -s /opt/botless/botless "$d/usr/bin/botless"
  cp packaging/linux/botless.desktop "$d/usr/share/applications/"
  cp packaging/linux/botless.png "$d/usr/share/icons/hicolor/256x256/apps/"
  cp "$work/LICENZE.txt" "$d/usr/share/doc/botless/copyright"
  cat >"$d/DEBIAN/control" <<EOF
Package: botless
Version: $version
Architecture: $arch
Maintainer: Botless
Section: office
Priority: optional
Depends: libgtk-4-1, libwebkitgtk-6.0-4, libpulse0, libxtst6, libx11-6, pulseaudio-utils
Recommends: ffmpeg
Description: Note delle riunioni senza bot
 Registra l'audio del computer, trascrive e riassume le riunioni.
EOF
  chmod -R u+rwX,go+rX,go-w "$d"
  dpkg-deb --root-owner-group --build "$d" "$dist/botless_${version}_$arch.deb"
  ;;
*) # Windows
  export GOOS=windows GOARCH=amd64 CGO_ENABLED=1
  windres=windres
  if command -v x86_64-w64-mingw32-gcc >/dev/null && [[ $(uname -s) == Linux ]]; then
    export CC=x86_64-w64-mingw32-gcc HELPERS_TARGET=windows
    windres=x86_64-w64-mingw32-windres
  fi
  w="$work/win"
  mkdir "$w"
  v="${version//./,},0"
  cat >"$work/app.rc" <<EOF
1 ICON "botless.ico"
1 24 "app.manifest"
1 VERSIONINFO
FILEVERSION $v
PRODUCTVERSION $v
BEGIN
  BLOCK "StringFileInfo"
  BEGIN
    BLOCK "041004B0"
    BEGIN
      VALUE "FileDescription", "Botless"
      VALUE "ProductName", "Botless"
      VALUE "FileVersion", "$version"
      VALUE "ProductVersion", "$version"
    END
  END
  BLOCK "VarFileInfo"
  BEGIN
    VALUE "Translation", 0x410, 1200
  END
END
EOF
  # The linker takes it from the folder of the package.
  syso="$root/botless_windows_amd64.syso"
  trap 'rm -rf "${work:?}" "${syso:?}"' EXIT
  (cd packaging/windows && $windres -I . -O coff "$(cygpath -m "$work/app.rc" 2>/dev/null || echo "$work/app.rc")" "$(cygpath -m "$syso" 2>/dev/null || echo "$syso")")
  go build -trimpath -tags production -ldflags "$flags -H windowsgui" -o "$w/Botless.exe" .
  # The file system does not tell Botless.exe from botless.exe.
  go build -trimpath -ldflags "$flags" -o "$w/botless-cli.exe" ./cmd/botless
  dlls="$(sherpa windows)"
  cp "${dlls//\\//}/lib/x86_64-pc-windows-gnu/"{sherpa-onnx-c-api,onnxruntime}.dll "$w/"
  for l in libstdc++-6 libgcc_s_seh-1 libwinpthread-1; do
    f="$("${CC:-gcc}" -print-file-name=$l.dll)"
    if [[ -e $f ]]; then cp "$f" "$w/"; fi
  done
  native/helpers.sh "$w"
  cp "$work/LICENZE.txt" "$w/"
  chmod u+w "$w"/*
  if [[ -n ${SIGNTOOL_ARGS:-} ]]; then MSYS2_ARG_CONV_EXCL='*' signtool sign $SIGNTOOL_ARGS /fd sha256 "$(cygpath -w "$w")\\*.exe"; fi
  out="$dist/Botless-Setup-$version.exe"
  path() { cygpath -w "$1" 2>/dev/null || echo "$1"; }
  (cd packaging/windows && makensis -V2 "-DVERSION=$version" "-DSRC=$(path "$w")" "-DOUT=$(path "$out")" installer.nsi)
  if [[ -n ${SIGNTOOL_ARGS:-} ]]; then MSYS2_ARG_CONV_EXCL='*' signtool sign $SIGNTOOL_ARGS /fd sha256 "$(path "$out")"; fi
  ;;
esac
ls -l "$dist"
