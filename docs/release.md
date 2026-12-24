# Releasing and installing

## Build a release

Requires Go 1.27+, Git, Python 3 and `sha256sum` (the existing development tools).

```bash
make release VERSION=1.2.3          # VERSION uses the exact tag, otherwise 0.0.0-dev+<sha>
```

Writes to `dist/` (git-ignored): static binaries (`CGO_ENABLED=0`, stamped with the
version) `speedtest-agent-linux-amd64`, `speedtest-agent-linux-arm64`,
`speedtest-center-linux-amd64`, `speedtest-migrate-linux-amd64`, the agent unit
`speedtest-agent.service`, `SHA256SUMS` and `release.json`. Verify with
`cd dist && sha256sum -c SHA256SUMS`. `speedtest-agent-linux-amd64 version` prints the
stamped version.

## Serve the installer from the command center

Set both variables in the center's `.env` (see `.env.example`):

```bash
SPEEDTEST_PUBLIC_URL=https://speedtest.example.com   # the address agents use
SPEEDTEST_RELEASE_DIR=/opt/speedtest/dist            # the directory made by make release
APP_KEY=...                                           # private base64 encoding of 32 random bytes
```

The center then serves `GET /install.sh` and `GET /download/<artifact>` (only the agent
binaries, the unit and `SHA256SUMS`; nothing else in the directory is reachable). The
public URL is written into the script from configuration, never from the request, so a
forged `Host` header cannot redirect a download. Without these variables both routes are
absent.

The owner-authenticated SSH installer also requires a valid `APP_KEY`, since its
idempotency record covers an in-memory SSH credential request without storing an
offline-guessable credential digest.

## Install an agent

On the node, as root (the dashboard shows the one-time token when you add a node):

```bash
curl -fsSL https://speedtest.example.com/install.sh | sudo sh -s -- --token TOKEN --name vm1
```

The script detects the architecture (x86_64 or aarch64), downloads the agent and
`SHA256SUMS`, **refuses to install on a checksum mismatch**, creates the `speedtest-agent`
system user, enrols the node with the token, installs the systemd unit and starts it. The
token is single use and short lived; this public bootstrap script accepts it as a
command-line argument. The owner-authenticated SSH installer passes its fresh
enrollment token to the agent through standard input instead.

### Public distribution: manual install

The public agent has no built-in server list. Put an operator-approved LibreSpeed
server list (JSON) on the machine first and pass its absolute path to the installer:

```bash
curl -fsSL https://speedtest.example.com/install.sh | sudo sh -s -- \
  --token TOKEN --name vm1 \
  --librespeed-local-json /opt/speedtest/librespeed-servers.json
```

The path must be absolute, may contain only letters, digits and `. _ / + -`, and must not
contain a `..` component. The installer checks this, and that the file exists on the machine,
before it downloads anything or enrols the node, and refuses the install otherwise. A public
build of the dashboard asks for this path in the add-node wizard, shows the command only
for a valid path and keeps **I ran the command** disabled until then. Private builds and
the demo show the original command.

### Upgrade an existing public install

On the node, as root, run the command from the Center this agent is enrolled with:

```bash
curl -fsSL https://speedtest.example.com/install.sh | sudo sh -s -- --upgrade
```

`--upgrade` exists only in the public installer and takes no other argument (no token, name or
server list). It reads the Center address and the LibreSpeed server list path from
`/etc/speedtest-agent/.env` as data; the file is never sourced. It changes nothing unless:

- `credential`, `config.yaml`, `.env`, the installed agent and `librespeed-cli`, and the unit are
  regular files, not symlinks, and the `speedtest-agent` user exists;
- `SPEEDTEST_AGENT_CENTER` is exactly this Center's address, so a node of another Center is refused;
- `SPEEDTEST_LIBRESPEED_BINARY` and `SPEEDTEST_LIBRESPEED_LOCAL_JSON` are each set once, and the
  list is a regular file whose path follows the rules above;
- the agent and unit downloaded from this Center match the pinned `SHA256SUMS`, and that new
  agent accepts the installed server list when run as `speedtest-agent`.

If the installed agent and unit are already identical it reports "nothing to do" and does not
restart. Otherwise it takes a lock (the directory `/usr/local/bin/speedtest-agent.lock`, removed on
exit; a second upgrade is refused while it exists, so delete it by hand only after a killed upgrade),
stages the new files beside the installed ones, keeps the old ones as hard links, renames each file
into place, reloads systemd, restarts `speedtest-agent` and requires it to still be active three
seconds later. A failure while staging leaves the live files alone and does not restart the service.
A failure after the first rename, or INT/TERM at that point, puts the previous agent and unit back
with their exact content and mode and restarts the service; if that cannot be done it names the
kept `*.old.<pid>` files. `credential`,
`config.yaml`, `.env` and the installed `librespeed-cli` are never rewritten and LibreSpeed is not
downloaded. The upgrade uses only the install command's own pinned downloads; there is no new
binary, endpoint or update metadata.

The fresh-install command still stops with "existing installation detected" when `credential`,
`config.yaml` or `.env` exists. For a private build, or a repair that `--upgrade` refuses, use the
agent update or repair procedure ([agent-update.md](agent-update.md)).

## Tests

`make test-install` runs ShellCheck and `scripts/test-install.sh`, which installs into a
temporary root from a fake download server and covers a normal install on both
architectures, a tampered download, an unsupported architecture, bad input and the
non-root refusal. It also covers the public `--upgrade`: a successful upgrade that keeps
credentials and settings, a repeat that is a no-op, extra arguments, a foreign Center, symlinks,
an incomplete install, an invalid server list, a failed staging step, a held lock and a rename that
fails after the agent was replaced (both files come back with their mode and nothing is downloaded).
A node named `branch --upgrade edge` is checked as a name. Real-mode restart and
rollback need systemd and are not exercised there; try them on a test node. The Go side is
covered by `internal/center/install`.

## Release notes and changelog

### Integrating concurrent changes

Each user-visible change adds a single line per applicable category under
`## [Unreleased]` in `CHANGELOG.md`: `- JOOST-123: What changed for the user.`
Use Added, Changed, Fixed, Removed, Security in that order, with ticket numbers
descending within a category. One ticket may have distinct changes in different
categories. Use LF line endings. Do not edit published sections. Work stays on
ticket branches and goes through the normal reviewed pull request to `develop`.

Use `python3 scripts/changelog.py` at the integration point. Run from the repository
root with the **reviewed base** and each independently reviewed source revision.
Each source must retain every base entry in its original category. Sources can
add different entries independently. The script combines identical entries once
and rejects conflicting text, duplicate entries or headings in a source, and
any change to the introduction or released history. Resolve conflicting wording
or intentional removals through review before choosing a new base. The script
writes only to stdout.

For example, when Git reports a conflict, inspect the base and both sides in the
unmerged index. Before staging the resolution, generate a candidate and inspect
its diff. Use this only when all three snapshots contain the same release history.

```bash
mkdir -p .tmp
python3 scripts/changelog.py :1 :2 :3 --assemble > .tmp/notes.md &&
  git diff --no-index -- CHANGELOG.md .tmp/notes.md
```

A diff exits 1 for differences. If assembly failed, discard the output. After
review, copy the approved candidate to `CHANGELOG.md` and run
`python3 scripts/changelog.py :1 :2 :3 --working-tree --check JOOST-9 JOOST-10`
before staging, replacing the example keys with the full expected list. This
checks only the local file. On a ticket branch use `HEAD :0` as the inputs to
compare the working file against the base and staged changelog. No new check
is required for unrelated changes.

### Release reconciliation (JOOST-228)

Before cutting a release, freeze the independent source SHAs and the approved
list of ticket keys with release notes. Include the current cycle's previous
entries and use only the final versions of the intended notes. Supply the
committed candidate SHA or ref with `--candidate`. The check resolves it once,
compares the committed file byte for byte with the assembly, checks the ticket
set and prints the full commit SHA on success. Local edits cannot affect the
comparison. Never derive the expected keys from the file being checked. This
example checks the JOOST-233 branch against its reviewed base and original
ticket commit. For a later candidate supply its actual reviewed inputs,
including the previous accepted integration and each pending ticket, and its
full list of keys.

```bash
python3 scripts/changelog.py 83b44f3 a57cb20 --candidate HEAD --check \
  JOOST-172 JOOST-176 JOOST-189 JOOST-190 JOOST-192 JOOST-202 JOOST-204 \
  JOOST-207 JOOST-208 JOOST-212 JOOST-213 JOOST-217 JOOST-233
```

Retain the command, inputs, candidate SHA and result. A difference stops the
release. For a history discrepancy compare with the last tag and request an
explicit disposition. At `83b44f3`, commit `273ba90` had already placed JOOST-183
in the 1.1.0 section after the tag. The check preserves that existing baseline.
Track this exception in the release review. Do not silently repeat the entry or
rewrite the published section.

To roll back an uncommitted resolution, restore the saved inputs and reassemble
from the reviewed snapshots. After merge, use a corrective pull request from
current `develop`, reconcile all retained entries and rerun the check. Never
rewrite shared branches or tags.

### Carrying the verified notes into a release

The owner decides when to release. There is no automatic tag or publication.
Save the full approved commit ID as `CANDIDATE` alongside the reconciliation
result. Set `VERSION` to the approved SemVer without the v prefix and `DAY`
to the approved ISO date. Use the recorded values again if resuming later.
Before editing, start from a clean checkout at that exact commit. Run from
the repository root and stop on any error.

```bash
test -n "$CANDIDATE" && test "$(git rev-parse HEAD)" = "$CANDIDATE" &&
  test -z "$(git status --porcelain --untracked-files=normal)" &&
  git diff --exit-code "$CANDIDATE" -- CHANGELOG.md
```

On the release branch, insert the heading `## [x.y.z] - YYYY-MM-DD` and a
blank line immediately below the existing blank line after `## [Unreleased]`.
Keep the entries and history byte-identical. Submit the versioned changelog
through the normal reviewed pull request. Record the approved release commit
as `RELEASE`. In a clean checkout of that commit, run this comparison before
building and again before tagging, including after any interruption.

```bash
python3 - "$CANDIDATE" "$RELEASE" "$VERSION" "$DAY" <<'PY'
import subprocess
import sys

candidate, release, version, day = sys.argv[1:]
def git(*args):
    return subprocess.check_output(["git", *args])

if not all((candidate, release, version, day)):
    sys.exit("Missing recorded release inputs")
for sha in (candidate, release):
    if git("rev-parse", "--verify", "--end-of-options", sha + "^{commit}").decode().strip() != sha:
        sys.exit("Use the full recorded commit ID")
if git("rev-parse", "HEAD").decode().strip() != release or git("status", "--porcelain"):
    sys.exit("Expected a clean checkout of the approved release commit")
if git("diff", "--name-only", candidate, release) != b"CHANGELOG.md\n":
    sys.exit("Candidate content changed. Reconcile the new candidate first.")
notes = git("show", candidate + ":CHANGELOG.md")
marker = b"## [Unreleased]\n\n"
heading = f"## [{version}] - {day}\n\n".encode()
if notes.count(marker) != 1 or git("show", release + ":CHANGELOG.md") != notes.replace(marker, marker + heading):
    sys.exit("Versioned notes differ from the approved changelog")
print("Verified release notes", candidate, release, version, day)
PY
```

If a check fails, retain local work separately and restart from the recorded
commits. Reconcile again if the candidate changes. After verification run
`make ci && make release VERSION="$VERSION"`. Verify the manifest commit is
`$RELEASE` and check the published checksums. Tag the verified release commit
explicitly as `v$VERSION`. Publish the entries from its versioned section
using the format below.

```markdown
## x.y.z - YYYY-MM-DD

Highlights: one or two sentences for a non-technical reader.

### Added / Changed / Fixed / Security
- ...

### Upgrade notes
- Migrations to run, configuration to change, agents to update.

### Checksums
Attach `SHA256SUMS`.
```

## Self-update

Installed agents can update themselves from an advertised release; see [agent-update.md](agent-update.md).

## Release advertisement manifest

`make release` writes `dist/release.json` from the same version stamp used in the
binaries and the entries in `SHA256SUMS`:

```json
{"version":"1.2.3","commit":"<git sha>","builtAt":"2026-11-05T00:00:00Z","files":{"speedtest-agent-linux-amd64":"<64 hex sha256>","speedtest-agent-linux-arm64":"<64 hex sha256>"}}
```

The actual inventory also includes the center, migrator and service unit. Exact
version tags strip the optional `v` prefix; untagged builds use
`0.0.0-dev+<short sha>`. `VERSION=x.y.z` overrides the stamp. Publish the whole
directory atomically so binaries, checksums and manifest always agree.

The center reads `SPEEDTEST_RELEASE_DIR/release.json` at most once per minute,
including failed reads. It validates SemVer, nonempty commit, RFC3339 build time,
64-digit hexadecimal hashes and the fixed artifact name of every entry. A regular
file is required only for an artifact the center serves: the two agent binaries
and `speedtest-agent.service`. A center or migrator entry is accepted and is not
advertised. A manifest that names no served artifact is rejected. Until the
first successful load, there is no automatic update indicator. On later failures
the catalog keeps its last validated manifest for both node and configuration
responses. An unreadable manifest never fails these API requests.
See [refresh and recovery](agent-update.md#manifest-refresh) for
warning fields and download verification.

Agents identify themselves as `speedtest-agent/<version> (<goos>/<goarch>)` in
enrollment and control. The existing node agent column retains this string; owner
responses omit the platform suffix. Old identifiers default to linux/amd64.
Unsupported platforms are never offered an artifact.

When no explicit non-null `settings.agentRelease` exists, `/api/agent/config`
returns the matching `speedtest-agent-<os>-<arch>` entry as `release` (version,
configured public download URL, sha256) only for older stable agents, preventing
automatic downgrades or replacement of development builds. Its existing content
ETag changes with the advertisement. Owner node views use the same release source and set
`updateVersion` only for a strictly newer SemVer version. Equal/newer agents and
development/prerelease agent builds have a null indicator. Explicit stored
`settings.agentRelease` remains authoritative for both views. The signed update
flow is unchanged. `release.json` itself is not publicly served.

Verification: `TestPublishedReleaseFlow` is a browser-free integration test of
publication, per-platform heartbeat storage, owner list/detail, agent config,
real artifact downloads, explicit overrides and invalid-manifest fallback.
Browser scenario `SC-NODE-08` verifies that a published release enables the Update
action and queues the advertised version through the real center.

## LibreSpeed installation

The public installer also installs `librespeed-cli` next to the agent. The default
upstream release is 1.0.14; it downloads the architecture-specific Linux archive
and `checksums.txt`, verifies SHA-256 before installing either executable, and
extracts only the CLI member. `SPEEDTEST_LIBRESPEED_INSTALL_VERSION` and
`SPEEDTEST_LIBRESPEED_INSTALL_URL` select an approved version/mirror (defaults in
`.env.example`); pass these environment values to the installer process. An
invalid checksum aborts installation. Existing installer ownership and enrollment
behavior is unchanged.
