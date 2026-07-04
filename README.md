# GoSemantics (`gosem`)

A small, predictable release‑versioning tool for CI pipelines — a friendlier
alternative to [semantic-release](https://github.com/semantic-release/semantic-release).

`gosem` decides the next version, tags your release, and hands that version to
the rest of your pipeline. It is a **single, dependency‑free Go binary**: no
`node_modules`, no plugins, no config file required.

---

## Why this exists

semantic-release fused two decisions that should be separate:

1. **Should we release right now?**
2. **How big is the version jump — patch, minor, or major?**

It answered *both* automatically by reading commit messages on every push. That
causes real pain:

- Forget a `feat:` prefix → it can't classify the commit → the pipeline breaks.
- Push a test commit that happens to say `fix:` → surprise version bump.
- It tags *early*, so a later failed step (e.g. a Docker build) leaves a version
  pointing at artifacts that were never published — and re-running won't recover.

**`gosem`'s philosophy:**

> A release is something a human **deliberately does**, not something that
> happens *to* you on every push.

- **You choose the bump.** `gosem` never guesses and never releases on its own.
- **"No release needed" is success** (exit `0`), never a pipeline failure.
- **Deciding and committing are separate.** `gosem next` is read‑only;
  `gosem release` is the only thing that touches git.
- **One version, everywhere.** The computed version is emitted as data so your
  Docker image tag and git tag can never drift.

---

## Install

Requires Go 1.23+.

```bash
git clone <your-repo-url> gosem && cd gosem
go build -o gosem ./...
./gosem help
```

---

## Quick start

```bash
# What WOULD the next minor release be? (changes nothing)
gosem next --bump minor
#   -> 0.1.0   (summary is printed to stderr, the bare version to stdout)

# Actually cut that release: create the tag locally...
gosem release --bump minor

# ...and push it to origin:
gosem release --bump minor --push
```

If you run `gosem release` with **no** `--bump`, it refuses on purpose:

```bash
gosem release
#   gosem: no bump level given — pass --bump major|minor|patch,
#   or opt in to auto-detection with --from commits
#   exit code: 1
```

Silence is safe: no `--bump` (and no `--from`) means no release.

---

## Commands

| Command | What it does | Side effects |
|---|---|---|
| `gosem next` | Compute and print the next version | **None** (read‑only) |
| `gosem release` | Create (and optionally push) the git tag | Creates a tag |
| `gosem version` | Print gosem's own version | None |
| `gosem help` | Show usage | None |

---

## Flags

| Flag | Applies to | Meaning |
|---|---|---|
| `--bump <level>` | both | `major` \| `minor` \| `patch`. Required unless `--from` is set. |
| `--version <x.y.z>` | both | Release this **exact** version, skipping bump math. Idempotent. |
| `--from <source>` | both | Opt in to auto-detection instead of `--bump`. Currently: `commits`. |
| `--prefix <s>` | both | Tag prefix (default `v`), e.g. `v1.2.3`. |
| `--format <f>` | both | `plain` \| `json` \| `dotenv` \| `github` (default `plain`). |
| `--output <file>` | both | Also write the result to this file. |
| `--no-zero-major` | both | In `0.x`, let a breaking change reach `1.0.0` (default: stay in `0.x`). |
| `--dry-run` | `release` | Print what would happen; don't tag. |
| `--push` | `release` | Push the new tag to `origin`. |
| `--message <s>` | `release` | Annotated‑tag message (default `Release <version>`). |

---

## Three ways to decide the bump ("teams decide")

Different teams have different discipline. `gosem` supports several avenues and
defaults to the safest.

### 1. Explicit (default, recommended)

You state the intent; `gosem` does the arithmetic.

```bash
gosem release --bump minor        # v1.3.0 -> v1.4.0
```

### 2. Absolute version

Target an exact version. Great for the tag‑last pattern (below) because it makes
retries idempotent.

```bash
gosem release --version 1.4.0 --push
```

### 3. Conventional commits (opt‑in)

For teams that *want* automation. Off by default — it only runs when asked.

```bash
gosem next --from commits
```

Rules when `--from commits` is used:

| Commit | Bump |
|---|---|
| `fix:` / `perf:` | patch |
| `feat:` | minor |
| `feat!:` or a `BREAKING CHANGE` footer | major |
| a commit containing `[skip release]` | ignored |

Even here, forgetting a prefix just yields **"no release"** (safe), never a
broken pipeline.

> A **VERSION‑file** avenue (edit a file in a PR; `gosem` tags to match) is on
> the roadmap.

---

## Output formats

`gosem` emits the version in whatever shape your pipeline wants.

```bash
gosem next --bump minor --format plain      # 0.1.0   (default)

gosem next --bump minor --format github     # for $GITHUB_OUTPUT
# version=0.1.0
# tag=v0.1.0
# should_release=true
# bump=minor

gosem next --bump minor --format dotenv     # source-able env file
# GOSEM_VERSION=0.1.0
# GOSEM_TAG=v0.1.0
# GOSEM_SHOULD_RELEASE=true
# GOSEM_BUMP=minor

gosem next --bump minor --format json        # machine-readable
```

Use `--output version.txt` to also write the result to a file.

---

## The tag‑last pattern (the important part)

This is how `gosem` solves the "failed pipeline left a bad version" problem
**without any manual version typing.**

Treat the git tag like a database transaction's `COMMIT`: compute the version
early, but only tag *after* every artifact has succeeded.

```bash
# 1. Decide the version ONCE. Deterministic, no side effects, no human typing a number.
V=$(gosem next --bump minor)          #  ->  1.4.0

# 2. Build & publish artifacts with that exact version.
docker build -t myapp:"$V" . && docker push myapp:"$V"

# 3. Run tests, etc...

# 4. LAST STEP ONLY: commit the release by tagging the captured version.
gosem release --version "$V" --push   #  tags v1.4.0
```

Why this is safe:

- **A step before the tag fails?** No tag was created, so a retry recomputes the
  **identical** `1.4.0` (the latest tag is unchanged) and finishes cleanly.
- **The tag step is re-run?** `--version` targets an absolute version, so if
  `v1.4.0` already exists, `gosem` reports *"already exists — nothing to do"* and
  exits `0`. No accidental jump to `1.5.0`, no failure.
- **The human's only input was the word `minor`** — chosen once. The number was
  computed and carried in a variable.

---

## CI usage (GitHub Actions)

This repo ships three example workflows in `.github/workflows/`.

### `version.yml` — read-only, every push, **zero permissions**

Runs on every push/PR, tags nothing, needs `contents: read`. Safe even at a
locked‑down company. Use it to label Docker images and name artifacts.

```yaml
- name: Preview the next version (informational)
  id: ver
  run: ./gosem next --from commits --format github >> "$GITHUB_OUTPUT"
# later steps read ${{ steps.ver.outputs.version }}
```

### `release.yml` — manual, deliberate, **tag-last**

Triggered by `workflow_dispatch` with a `bump` dropdown (`patch`/`minor`/`major`)
and a `dry_run` toggle. A normal push never lands here, so there are no surprise
bumps. It computes once, builds artifacts, then tags last.

### `docker-integration-test.yml` — the no-drift guard

Proves the version `gosem` computes reaches **both** the Docker image tag and the
git tag as the same value. It uses a *faux* `docker` (a shell function that
records the tag it was handed), so it needs no daemon, registry, or secrets — and
it **fails the pipeline** if the two ever drift.

> **Important CI detail:** always check out with `fetch-depth: 0`. The default
> shallow clone has no tags, so `gosem` would think there's no history.

---

## Working without admin permissions

Because a release is *just a git tag*, you never truly need CI to have special
powers:

| Step | Needs | Where it can run |
|---|---|---|
| `gosem next` | nothing (read‑only) | CI, on every push |
| `gosem release --push` | ability to push a tag | CI **or** a developer's machine |

If your org won't let CI push tags, a developer just runs
`gosem release --version 1.4.0 --push` from their own terminal using the git
credentials they already have. Meanwhile `gosem next` still gives you consistent
Docker image tags in CI with zero permissions.

---

## Exit codes

| Code | Meaning |
|---|---|
| `0` | Success — **including "nothing to release"** |
| `1` | Real error (not a git repo, invalid flag, bad `--version`, git failure) |

`gosem` is deliberate about this: a "no release" outcome must **never** fail your
pipeline.

---

## Roadmap

- VERSION‑file avenue (edit a file in a PR; `gosem` tags to match).
- Changelog generation.
- GitHub Release creation.
- Prerelease channels (`-rc.1`, `-beta.2`, …).

---

## License

TBD.
