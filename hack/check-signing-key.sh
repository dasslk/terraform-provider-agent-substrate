#!/usr/bin/env bash
# Says what is wrong with the signing secrets, without showing any part of them.
# Reads GPG_PRIVATE_KEY (ASCII-armored, or that in base64) and GPG_PASSPHRASE.
set -euo pipefail

fail() { echo "::error title=Signing key::$1"; exit 1; }

key=${GPG_PRIVATE_KEY:-}
begin='-----BEGIN PGP PRIVATE KEY BLOCK-----'
end='-----END PGP PRIVATE KEY BLOCK-----'

[ -n "$key" ] || fail "GPG_PRIVATE_KEY is empty or not set."
[ -n "${GPG_PASSPHRASE:-}" ] || fail "GPG_PASSPHRASE is empty or not set."
[[ $GPG_PASSPHRASE != *"-----BEGIN"* && $GPG_PASSPHRASE != LS0tLS1CRUdJTi* ]] || fail "GPG_PASSPHRASE holds a key: the two secrets may be swapped."
[ "$key" != "$GPG_PASSPHRASE" ] || fail "GPG_PRIVATE_KEY and GPG_PASSPHRASE are the same."

form="armored text"
if [[ $key != *-----* ]]; then
  form="base64"
  key=$(base64 -d <<<"$key" 2>/dev/null | tr -d '\0') || fail "GPG_PRIVATE_KEY is neither an armored key nor valid base64."
  [[ $key == *-----* ]] || fail "GPG_PRIVATE_KEY is neither an armored key nor the base64 of one."
fi
key=${key//$'\r'/}

[[ $key != *"BEGIN PGP PUBLIC KEY"* ]] || fail "GPG_PRIVATE_KEY ($form) holds the public key."
[[ $key == *"$begin"* ]] || fail "GPG_PRIVATE_KEY ($form) has no complete BEGIN line."
[[ $key == *"$end"* ]] || fail "GPG_PRIVATE_KEY ($form) has no complete END line: it is cut off."
grep -qxF -- "$begin" <<<"$key" || fail "GPG_PRIVATE_KEY ($form) has other text on the BEGIN line: line breaks were lost, or it is indented."
grep -qxF -- "$end" <<<"$key" || fail "GPG_PRIVATE_KEY ($form) has other text on the END line: line breaks were lost, or it is indented."
echo "The signing key is complete ($form)."
