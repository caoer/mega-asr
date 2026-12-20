#!/bin/sh
# wechat-channel.sh — the WeChat test channel of Mega Voice for one person's
# Mac: Mega Voice with WeChat recognition, as its own app (bundle id
# app.0xdao.megavoice.wechat, name "Mega Voice 微信版"), with
# no release feed: it never updates itself. It carries the engine CLI
# (bin/llama-funasr-cli) and downloads the models its root lacks from
# Hugging Face at first launch, so it runs on a Mac with no other Mega Voice.
#
#   wechat-channel.sh binary OUT     any host with Go: the darwin arm64 binary
#   wechat-channel.sh app BINARY DIR on a Mac: DIR/MegaVoice.app, signed, and
#                                    DIR/MegaVoice-wechat.zip
#
# SIGN_P12 (a PKCS#12 code-signing identity) and SIGN_P12_PASS (a file
# holding its password) sign the app with that identity, through a keychain
# made for the run. Its designated requirement then names the bundle id and
# the certificate, which every build shares, so macOS keeps the app's TCC
# grants (Accessibility, Microphone, Screen Recording) from one build to the
# next. Without SIGN_P12 the app is signed ad hoc: the requirement is the
# build's own hash, and each build is granted anew.
#
# It shares the daily app's config, takes and state directory, so the two
# never run at once: serve's lock refuses the second (the daily one quits
# first). Its bundle is MegaVoice.app, the daily app's file name: in one
# folder the second replaces the first.
set -eu
here=$(cd "$(dirname "$0")/.." && pwd)
name='Mega Voice 微信版'
# LC_UUID: constant for this app, so Local Network's Allow survives a rebuild
uuid=367c195b5c4742a78ba515d082615ad2
case ${1:-} in
binary)
  [ $# -eq 2 ] || { echo "usage: wechat-channel.sh binary OUT" >&2; exit 2; }
  rev=$(git -C "$here" rev-parse --short=7 HEAD)
  cd "$here"
  CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -o "$2" \
    -ldflags "-s -w -B 0x$uuid -X github.com/caoer/mega-asr/internal/app.Build=$rev -X github.com/caoer/mega-asr/internal/app.Channel=wechat -X 'github.com/caoer/mega-asr/internal/app.AppName=$name'" \
    ./cmd/megavoice
  ;;
app)
  [ $# -eq 3 ] || { echo "usage: wechat-channel.sh app BINARY DIR" >&2; exit 2; }
  mkdir -p "$3"
  bin=$(mktemp -d)/megavoice
  cp "$2" "$bin"
  CHANNEL=wechat NAME=$name sh "$here/scripts/bundle.sh" "$bin" "$3/MegaVoice.app"
  install -m755 "$here/bin/llama-funasr-cli" "$3/MegaVoice.app/Contents/MacOS/llama-funasr-cli"
  id=- kc=
  if [ -n "${SIGN_P12:-}" ]; then
    kc=$(mktemp -d)/sign.keychain-db
    kp=$(openssl rand -hex 12)
    security create-keychain -p "$kp" "$kc"
    trap 'security delete-keychain "$kc"' EXIT
    security set-keychain-settings "$kc"
    security unlock-keychain -p "$kp" "$kc"
    security import "$SIGN_P12" -k "$kc" -P "$(cat "$SIGN_P12_PASS")" -T /usr/bin/codesign >/dev/null
    security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k "$kp" "$kc" >/dev/null
    id=$(security find-identity -p codesigning "$kc" | sed -n 's/^ *1) \([0-9A-F]\{40\}\) .*/\1/p')
    [ -n "$id" ] || { echo "wechat-channel.sh: $SIGN_P12 holds no code-signing identity" >&2; exit 1; }
  fi
  codesign --force --sign "$id" ${kc:+--keychain "$kc"} "$3/MegaVoice.app/Contents/MacOS/llama-funasr-cli"
  codesign --force --sign "$id" ${kc:+--keychain "$kc"} --identifier app.0xdao.megavoice.wechat "$3/MegaVoice.app"
  codesign --verify --strict --deep "$3/MegaVoice.app"
  rm -f "$3/MegaVoice-wechat.zip"
  ditto -c -k --keepParent "$3/MegaVoice.app" "$3/MegaVoice-wechat.zip"
  ;;
*)
  echo "usage: wechat-channel.sh binary OUT | app BINARY DIR" >&2
  exit 2
  ;;
esac
