#!/usr/bin/env bash
# Fails when a tracked file holds something CLAUDE.md ("Keeping private data
# out of the repo") forbids and a pattern can recognise. It is a backstop, not
# the rule: it cannot tell an invented name from a real one, so the staged
# diff still has to be read before every commit.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

fail=0

# Files that hold the owner's own data must never be tracked.
tracked=$(git ls-files | grep -E '(^|/)(\.pmx\.env|[^/]*\.env|mail-rules\.md|pmx-spam-record\.tsv)$' || true)
if [ -n "$tracked" ]; then
  echo "privacy-scan: these files must not be tracked:"
  echo "$tracked" | sed 's/^/  /'
  fail=1
fi

# check NAME PERL-REGEX: report every line of a tracked text file that matches.
check() {
  local name=$1 re=$2 hits
  hits=$(git ls-files -z -- . ':!go.sum' ':!scripts/privacy-scan.sh' |
    xargs -0 perl -ne '
      BEGIN { $re = shift; $re = qr/$re/ }
      if (-B $ARGV) { close ARGV; next }
      print "  $ARGV:$.: " . substr($_, 0, 160) . "\n" if /$re/;
      close ARGV if eof;
    ' "$re" | head -20)
  if [ -n "$hits" ]; then
    echo "privacy-scan: $name"
    echo "$hits"
    fail=1
  fi
}

# Addresses may only use domains reserved for examples (RFC 2606, RFC 6761).
# "module@v1.2.3" is a version, not an address.
check "an address on a real domain (use example.org, *.example or *.invalid)" \
  '(?i)[a-z0-9._%+*-]@(?!v?\d+\.\d)(?!(?:[a-z0-9-]+\.)*(?:example\.(?:com|org|net)|example|invalid|test|internalid)(?![a-z0-9-]|\.[a-z0-9]))[a-z0-9-]+(?:\.[a-z0-9-]+)+'

check "a home-directory path" \
  '(?:/Users/|/home/)(?!you\b|me\b|user\b|\$|<)[A-Za-z0-9._-]+'

check "a volume path (use /Volumes/Work in examples)" \
  '/Volumes/(?!Work\b)[A-Za-z0-9._-]+'

check "a SHA-256 fingerprint" \
  '(?i)(?:sha-?256|fingerprint)\W{0,4}(?!(?:ab|00|0|a|f)+\b)[0-9a-f]{64}\b'

check "a private key" \
  'BEGIN [A-Z ]*PRIVATE KEY'

check "an unshifted UIDVALIDITY from the probe account" \
  '\b1214[5-9]\d{4}\b'

if [ "$fail" -ne 0 ]; then
  echo
  echo "privacy-scan: failed. See CLAUDE.md, \"Keeping private data out of the repo\"."
  exit 1
fi
echo "privacy-scan: clean"
