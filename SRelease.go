// SRelease is a small, predictable alternative to semantic-release.
//
// Design goals (born from real semantic-release pain):
//   - "No release needed" is SUCCESS (exit 0), never a pipeline failure.
//   - Deciding a version and applying it are SEPARATE steps. `next` never
//     mutates anything; `release` is the only thing that touches git.
//   - It always explains WHY it chose a bump.
//   - It emits the version in boring, consumable formats so downstream
//     steps (Docker builds, etc.) just read a value instead of racing.
//   - Zero third-party dependencies: builds anywhere with just `go build`.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

const toolVersion = "0.1.0"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	switch os.Args[1] {
	case "next":
		os.Exit(cmdNext(os.Args[2:]))
	case "release":
		os.Exit(cmdRelease(os.Args[2:]))
	case "version", "--version", "-v":
		fmt.Println("gosem " + toolVersion)
	case "help", "--help", "-h":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(1)
	}
}

func usage() {
	fmt.Print(`gosem — predictable release versioning (an alternative to semantic-release)

USAGE:
  gosem next     [flags]   Show the next version. Never changes anything.
  gosem release  [flags]   Create (and optionally push) the git tag.
  gosem version            Print gosem's own version.

THE MAIN IDEA:
  You choose the bump. gosem never guesses and never releases on its own.

  gosem release --bump minor      -> tags the next minor version
  gosem next    --bump patch      -> just prints it, changes nothing
  gosem release                   -> refuses: no --bump means no release

COMMON FLAGS:
  --bump <level>    major | minor | patch   (required unless --from is set)
  --version <x.y.z> Release this EXACT version, skipping bump math. Ideal for the
                    tag-last CI pattern: compute once with 'next', reuse here so
                    retries stay idempotent.
  --prefix <s>      Tag prefix (default "v"), e.g. v1.2.3
  --format <f>      plain | json | dotenv | github   (default plain)
  --output <file>   Also write the result to this file
  --from <source>   Opt in to auto-detection instead of --bump:
                      commits = decide the bump from conventional commit messages
  --no-zero-major   In 0.x, let a breaking change reach 1.0.0

RELEASE-ONLY FLAGS:
  --dry-run         Print what would happen; don't tag.
  --push            Push the new tag to origin.
  --message <s>     Annotated-tag message (default "Release <version>").
`)
}

// ---------------------------------------------------------------------------
// Commands
// ---------------------------------------------------------------------------

func cmdNext(args []string) int {
	f := parseFlags(args)
	res, err := analyze(f)
	if err != nil {
		fmt.Fprintln(os.Stderr, "gosem: "+err.Error())
		return 1
	}
	emit(res, f)
	// "No release" is a success, not a failure.
	return 0
}

func cmdRelease(args []string) int {
	f := parseFlags(args)
	res, err := analyze(f)
	if err != nil {
		fmt.Fprintln(os.Stderr, "gosem: "+err.Error())
		return 1
	}
	emit(res, f)

	if !res.ShouldRelease {
		fmt.Fprintln(os.Stderr, "Nothing to release. Exiting cleanly.")
		return 0
	}

	tag := f.prefix + res.Next.String()
	msg := f.message
	if msg == "" {
		msg = "Release " + tag
	}

	// Idempotent: if this exact tag already exists, don't fail the pipeline on
	// a re-run — just report it and exit cleanly.
	if _, err := git("rev-parse", "-q", "--verify", "refs/tags/"+tag); err == nil {
		fmt.Fprintf(os.Stderr, "Tag %s already exists — nothing to do.\n", tag)
		return 0
	}

	if f.dryRun {
		fmt.Fprintf(os.Stderr, "[dry-run] would create annotated tag %s (%q)\n", tag, msg)
		if f.push {
			fmt.Fprintf(os.Stderr, "[dry-run] would run: git push origin %s\n", tag)
		}
		return 0
	}

	if _, err := git("tag", "-a", tag, "-m", msg); err != nil {
		fmt.Fprintln(os.Stderr, "gosem: failed to create tag: "+err.Error())
		return 1
	}
	fmt.Fprintf(os.Stderr, "Created tag %s\n", tag)

	if f.push {
		if _, err := git("push", "origin", tag); err != nil {
			fmt.Fprintln(os.Stderr, "gosem: failed to push tag: "+err.Error())
			return 1
		}
		fmt.Fprintf(os.Stderr, "Pushed %s to origin\n", tag)
	}
	return 0
}

// ---------------------------------------------------------------------------
// Flags
// ---------------------------------------------------------------------------

type flags struct {
	prefix    string
	forceBump string
	version   string
	from      string
	format    string
	output    string
	zeroMajor bool
	dryRun    bool
	push      bool
	message   string
}

func parseFlags(args []string) flags {
	f := flags{prefix: "v", format: "plain", zeroMajor: true, from: "explicit"}
	for i := 0; i < len(args); i++ {
		a := args[i]
		next := func() string {
			i++
			if i < len(args) {
				return args[i]
			}
			return ""
		}
		switch a {
		case "--prefix":
			f.prefix = next()
		case "--bump":
			f.forceBump = next()
		case "--version":
			f.version = next()
		case "--from":
			f.from = next()
		case "--format":
			f.format = next()
		case "--output":
			f.output = next()
		case "--zero-major":
			f.zeroMajor = true
		case "--no-zero-major":
			f.zeroMajor = false
		case "--dry-run":
			f.dryRun = true
		case "--push":
			f.push = true
		case "--message":
			f.message = next()
		default:
			fmt.Fprintf(os.Stderr, "gosem: ignoring unknown flag %q\n", a)
		}
	}
	return f
}

// ---------------------------------------------------------------------------
// Analysis
// ---------------------------------------------------------------------------

type result struct {
	Current       Version  `json:"current"`
	Next          Version  `json:"next"`
	Bump          string   `json:"bump"`
	ShouldRelease bool     `json:"should_release"`
	Reasons       []string `json:"reasons"`
	FromTag       string   `json:"from_tag"`
}

func analyze(f flags) (result, error) {
	if _, err := git("rev-parse", "--git-dir"); err != nil {
		return result{}, fmt.Errorf("not a git repository (run this inside your repo)")
	}

	current, fromTag := latestTag(f.prefix)

	// Absolute target: "release exactly this version." This is what the
	// tag-last pipeline uses — `next` computes the number once, and we reuse
	// that exact value here so retries always target the same tag.
	if f.version != "" {
		target, ok := parseVersion(strings.TrimPrefix(f.version, f.prefix))
		if !ok {
			return result{}, fmt.Errorf("invalid --version %q (want X.Y.Z, e.g. 1.4.0)", f.version)
		}
		if !target.GreaterThan(current) {
			fmt.Fprintf(os.Stderr, "note: target %s is not greater than current %s\n",
				target.String(), current.String())
		}
		return result{
			Current:       current,
			Next:          target,
			Bump:          "explicit",
			FromTag:       fromTag,
			Reasons:       []string{"explicit version requested: " + target.String()},
			ShouldRelease: true,
		}, nil
	}

	var level Bump
	var reasons []string

	switch {
	case f.forceBump != "":
		// Explicit mode: the human told us the bump. Never guess.
		lvl, ok := parseBumpName(f.forceBump)
		if !ok {
			return result{}, fmt.Errorf("invalid --bump %q (use major, minor, or patch)", f.forceBump)
		}
		level = lvl
		reasons = append(reasons, "explicit bump requested: "+f.forceBump)

	case f.from == "commits":
		// Opt-in mode: read conventional commit messages.
		commits, err := commitsSince(fromTag)
		if err != nil {
			return result{}, err
		}
		level, reasons = classify(commits)

	default:
		// No --bump and no --from: refuse to guess. Silence is safe.
		return result{}, fmt.Errorf("no bump level given — pass --bump major|minor|patch, " +
			"or opt in to auto-detection with --from commits")
	}

	res := result{
		Current: current,
		Bump:    level.String(),
		FromTag: fromTag,
		Reasons: reasons,
	}

	if level == BumpNone {
		res.Next = current
		res.ShouldRelease = false
		return res, nil
	}

	res.Next = applyBump(current, level, f.zeroMajor)
	res.ShouldRelease = true
	return res, nil
}

// ---------------------------------------------------------------------------
// Commit classification
// ---------------------------------------------------------------------------

type commit struct {
	subject string
	body    string
}

// header: type(scope)!: description
var headerRe = regexp.MustCompile(`^(\w+)(\([^)]*\))?(!)?:`)

func classify(commits []commit) (Bump, []string) {
	level := BumpNone
	var reasons []string

	for _, c := range commits {
		if strings.Contains(c.subject, "[skip release]") || strings.Contains(c.body, "[skip release]") {
			reasons = append(reasons, "skip: "+c.subject+" ([skip release])")
			continue
		}

		breaking := strings.Contains(c.body, "BREAKING CHANGE") || strings.Contains(c.body, "BREAKING-CHANGE")
		typ := ""
		if m := headerRe.FindStringSubmatch(c.subject); m != nil {
			typ = m[1]
			if m[3] == "!" {
				breaking = true
			}
		}

		var this Bump
		switch {
		case breaking:
			this = BumpMajor
		case typ == "feat":
			this = BumpMinor
		case typ == "fix" || typ == "perf":
			this = BumpPatch
		default:
			this = BumpNone
		}

		if this > BumpNone {
			reasons = append(reasons, this.String()+": "+c.subject)
		}
		if this > level {
			level = this
		}
	}

	if len(reasons) == 0 {
		reasons = append(reasons, "no releasable commits found")
	}
	return level, reasons
}

// ---------------------------------------------------------------------------
// git helpers
// ---------------------------------------------------------------------------

func git(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	var out, errBuf strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return strings.TrimSpace(out.String()), nil
}

// latestTag returns the highest semver tag with the given prefix, plus the raw
// tag string. If none exist it returns 0.0.0 and "".
func latestTag(prefix string) (Version, string) {
	out, err := git("tag", "--list")
	if err != nil || out == "" {
		return Version{}, ""
	}
	var best Version
	var bestTag string
	found := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		v, ok := parseVersion(strings.TrimPrefix(line, prefix))
		if !ok {
			continue
		}
		if !found || v.GreaterThan(best) {
			best, bestTag, found = v, line, true
		}
	}
	return best, bestTag
}

// commitsSince returns commits after fromTag (or all commits if fromTag == "").
func commitsSince(fromTag string) ([]commit, error) {
	// Empty repo: no HEAD yet.
	if _, err := git("rev-parse", "HEAD"); err != nil {
		return nil, nil
	}
	rangeSpec := "HEAD"
	if fromTag != "" {
		rangeSpec = fromTag + "..HEAD"
	}
	// %x1f = field sep, %x1e = record sep — safe against newlines in bodies.
	out, err := git("log", rangeSpec, "--format=%s%x1f%b%x1e")
	if err != nil {
		return nil, err
	}
	var commits []commit
	for _, rec := range strings.Split(out, "\x1e") {
		rec = strings.Trim(rec, "\n")
		if rec == "" {
			continue
		}
		parts := strings.SplitN(rec, "\x1f", 2)
		c := commit{subject: strings.TrimSpace(parts[0])}
		if len(parts) > 1 {
			c.body = strings.TrimSpace(parts[1])
		}
		commits = append(commits, c)
	}
	return commits, nil
}

// ---------------------------------------------------------------------------
// Output
// ---------------------------------------------------------------------------

func emit(res result, f flags) {
	version := res.Next.String()
	tag := f.prefix + version

	var payload string
	switch f.format {
	case "json":
		b, _ := json.MarshalIndent(res, "", "  ")
		payload = string(b) + "\n"
	case "dotenv":
		payload = fmt.Sprintf("SRELEASE_VERSION=%s\nSRELEASE_TAG=%s\nSRELEASE_SHOULD_RELEASE=%t\nSRELEASE_BUMP=%s\n",
			version, tag, res.ShouldRelease, res.Bump)
	case "github":
		// Append to $GITHUB_OUTPUT so later steps read steps.<id>.outputs.version
		payload = fmt.Sprintf("version=%s\ntag=%s\nshould_release=%t\nbump=%s\n",
			version, tag, res.ShouldRelease, res.Bump)
	default: // plain — human-friendly summary on stderr, bare version on stdout
		fmt.Fprintf(os.Stderr, "current:  %s\n", orNone(res.FromTag))
		fmt.Fprintf(os.Stderr, "bump:     %s\n", res.Bump)
		for _, r := range res.Reasons {
			fmt.Fprintf(os.Stderr, "  - %s\n", r)
		}
		if res.ShouldRelease {
			fmt.Fprintf(os.Stderr, "next:     %s\n", tag)
		} else {
			fmt.Fprintln(os.Stderr, "next:     (no release)")
		}
		payload = version + "\n"
	}

	fmt.Print(payload)

	if f.output != "" {
		if err := os.WriteFile(f.output, []byte(payload), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "gosem: could not write output file: "+err.Error())
		}
	}
}

func orNone(s string) string {
	if s == "" {
		return "(none — first release)"
	}
	return s
}

// ---------------------------------------------------------------------------
// Semver
// ---------------------------------------------------------------------------

type Version struct {
	Major int `json:"major"`
	Minor int `json:"minor"`
	Patch int `json:"patch"`
}

func (v Version) String() string {
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
}

func (v Version) GreaterThan(o Version) bool {
	if v.Major != o.Major {
		return v.Major > o.Major
	}
	if v.Minor != o.Minor {
		return v.Minor > o.Minor
	}
	return v.Patch > o.Patch
}

func parseVersion(s string) (Version, bool) {
	// Drop any prerelease/build metadata for MVP.
	s = strings.SplitN(s, "-", 2)[0]
	s = strings.SplitN(s, "+", 2)[0]
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return Version{}, false
	}
	nums := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return Version{}, false
		}
		nums[i] = n
	}
	return Version{nums[0], nums[1], nums[2]}, true
}

// ---------------------------------------------------------------------------
// Bump levels
// ---------------------------------------------------------------------------

type Bump int

const (
	BumpNone Bump = iota
	BumpPatch
	BumpMinor
	BumpMajor
)

func (b Bump) String() string {
	switch b {
	case BumpPatch:
		return "patch"
	case BumpMinor:
		return "minor"
	case BumpMajor:
		return "major"
	default:
		return "none"
	}
}

func parseBumpName(s string) (Bump, bool) {
	switch strings.ToLower(s) {
	case "major":
		return BumpMajor, true
	case "minor":
		return BumpMinor, true
	case "patch":
		return BumpPatch, true
	default:
		return BumpNone, false
	}
}

func applyBump(v Version, level Bump, zeroMajor bool) Version {
	// In 0.x, a "major" (breaking) change conventionally bumps the minor,
	// so unfinished projects don't leap to 1.0.0 by accident.
	if level == BumpMajor && zeroMajor && v.Major == 0 {
		level = BumpMinor
	}
	switch level {
	case BumpMajor:
		return Version{v.Major + 1, 0, 0}
	case BumpMinor:
		return Version{v.Major, v.Minor + 1, 0}
	case BumpPatch:
		return Version{v.Major, v.Minor, v.Patch + 1}
	default:
		return v
	}
}
