#!/usr/bin/env bash
# Fixture-only prod.sh harness: fake make/docker/ssh in a private copy of the repository. Never touches a host.
set -uo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
T=$(mktemp -d) || exit 2
trap 'rm -rf -- "$T"' EXIT
repo=$T/repo
mkdir -p "$T/bin" "$repo/deploy" "$repo/migrations"
cp -r "$here/.." "$repo/deploy/prod"
printf 'one\n' >"$repo/migrations/00001_a.sql"
printf 'two\n' >"$repo/migrations/00002_b.sql"
export T PATH="$T/bin:$PATH"
IMG=sha256:$(printf '%064d' 1)
export IMG

# writes one self-consistent release into $1, every byte tagged with $2
cat >"$T/bin/fake-release" <<'EOS'
#!/usr/bin/env bash
set -e
mkdir -p "$1"; cd "$1"
for n in speedtest-agent-linux-amd64 speedtest-agent-linux-arm64 speedtest-center-linux-amd64 speedtest-migrate-linux-amd64 speedtest-agent.service; do
	printf '%s %s\n' "$n" "$2" >"$n"
done
sha256sum speedtest-* >SHA256SUMS
printf '{"build":"%s"}\n' "$2" >release.json
EOS
cat >"$T/bin/make" <<'EOS'
#!/usr/bin/env bash
dist=dist
for a in "$@"; do case $a in DIST=*) dist=${a#DIST=} ;; esac; done
exec fake-release "$dist" ONE
EOS
cat >"$T/bin/docker" <<'EOS'
#!/usr/bin/env bash
case $1 in
build) printf '%s\n' "$@" >"$T/build-args"
	cp "${!#}/dist/speedtest-center-linux-amd64" "$T/image-center"
	fake-release "$T/repo/dist" TWO ;; # another release build finishes in the same worktree
image) echo "$IMG" ;;
save) echo image ;;
run) echo 1000 ;;
esac
EOS
cat >"$T/bin/ssh" <<'EOS'
#!/usr/bin/env bash
echo "${!#}" >>"$T/ssh.log"
case ${!#} in
*'cat >'*release.tar*) cat >"$T/shipped.tar" ;;
*'image inspect'*) echo "$IMG" ;;
*) cat >/dev/null ;;
esac
EOS
chmod +x "$T/bin/"*

PASS=0 FAILN=0
t() { local d=$1; shift; if "$@"; then PASS=$((PASS + 1)); echo "ok   $d"; else FAILN=$((FAILN + 1)); echo "FAIL $d"; fi; }
prod() { PROD_VERSION=1.2.3 bash "$repo/deploy/prod/prod.sh" "$@" </dev/null >"$T/out" 2>&1; }
refused() { # PORT: rejected locally, nothing sent
	rm -f "$T/ssh.log"
	! PROD_PORT=$1 prod status && grep -q 'bad PROD_PORT' "$T/out" && [ ! -e "$T/ssh.log" ]
}
for port in 0 65536 abc 09; do t "prod.sh refuses port $port" refused "$port"; done
for port in 1 9 65535; do t "prod.sh accepts port $port" env PROD_PORT="$port" PROD_VERSION=1.2.3 bash "$repo/deploy/prod/prod.sh" status; done

sent() { rm -f "$T/ssh.log"; prod "$1" --schema-verified && grep -q "bundle.sh $1-schema-verified " "$T/ssh.log"; }
for verb in rollback recover; do t "prod.sh sends the attested $verb" sent "$verb"; done
no_attest() { rm -f "$T/ssh.log"; ! prod deploy --schema-verified && [ ! -e "$T/ssh.log" ]; }
t "prod.sh has no attested deploy" no_attest

t "deploy with a concurrent release build succeeds" prod deploy
shipped() { tar -xOf "$T/shipped.tar" speedtest-agent-linux-amd64 | grep -qx 'speedtest-agent-linux-amd64 ONE'; }
t "shipped bundle is the build the image was made from" shipped
t "image holds the same build" grep -qx 'speedtest-center-linux-amd64 ONE' "$T/image-center"
want="speedtest.schema=00001-$(printf 'one\n' | sha256sum | cut -d' ' -f1) 00002-$(printf 'two\n' | sha256sum | cut -d' ' -f1)"
t "image is labelled with the migrations of the build" grep -qxF "$want" "$T/build-args"

echo "SUMMARY $PASS ok, $FAILN FAIL"
[ "$FAILN" -eq 0 ] && [ "$((PASS + FAILN))" -eq 14 ]
