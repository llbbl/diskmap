package main

import (
	"os/exec"
	"strings"
	"testing"
)

// nextVersion gives the messages to the script the way `git log -z` prints them.
func nextVersion(t *testing.T, messages []string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errOut strings.Builder
	cmd := exec.CommandContext(t.Context(), "../../.github/scripts/next-version.sh", args...)
	for _, m := range messages {
		out.WriteString(m + "\x00")
	}
	cmd.Stdin = strings.NewReader(out.String())
	out.Reset()
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); cmd.ProcessState == nil {
		t.Fatal(err)
	}
	return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
}

func TestNextVersion_Bump(t *testing.T) {
	for _, tc := range []struct {
		name, from, want string
		messages         []string
	}{
		{"feat", "0.1.2", "0.2.0\n", []string{"feat: a\n"}},
		{"fix", "0.1.2", "0.1.3\n", []string{"fix: a\n"}},
		{"perf", "0.1.2", "0.1.3\n", []string{"perf: a\n"}},
		{"refactor", "0.1.2", "0.1.3\n", []string{"refactor: a\n"}},
		{"revert", "0.1.2", "0.1.3\n", []string{"revert: a\n"}},
		{"chore", "0.1.2", "", []string{"chore: a\n"}},
		{"docs", "0.1.2", "", []string{"docs: a\n"}},
		{"test", "0.1.2", "", []string{"test: a\n"}},
		{"style", "0.1.2", "", []string{"style: a\n"}},
		{"ci", "0.1.2", "", []string{"ci: a\n"}},
		{"build", "0.1.2", "", []string{"build: a\n"}},
		{"scope", "0.1.2", "0.1.3\n", []string{"fix(scan): a\n"}},
		{"unparsable", "0.1.2", "", []string{"wip\n", "feature: a\n", "Feat: a\n", "feat a\n", "feat:a\n", "feat: \n", "feat(): a\n", "\n"}},
		{"only the first line counts", "0.1.2", "0.1.3\n", []string{"fix: a\n\nfeat: b\n"}},
		{"highest first", "0.1.2", "0.2.0\n", []string{"feat: a\n", "fix: b\n", "docs: c\n"}},
		{"highest last", "0.1.2", "0.2.0\n", []string{"docs: a\n", "fix: b\n", "feat: c\n"}},
		{"merges", "0.1.2", "", []string{"Merge pull request #1 from a/b\n\nfeat: a\n", "Merge branch 'main' into b\n"}},
		{"merge and fix", "0.1.2", "0.1.3\n", []string{"Merge pull request #1 from a/b\n\nfeat: a\n", "fix: a\n"}},
		{"CRLF", "0.1.2", "0.1.3\n", []string{"fix: a\r\n\r\nbody\r\n", "feat: \r\n"}},
		{"no newline at the end", "0.1.2", "0.1.3\n", []string{"fix: a"}},
		{"two digits in the patch", "0.9.9", "0.9.10\n", []string{"fix: a\n"}},
		{"two digits in the minor", "0.9.9", "0.10.0\n", []string{"feat: a\n"}},
		{"no messages", "0.1.2", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if out, stderr, code := nextVersion(t, tc.messages, tc.from); out != tc.want || stderr != "" || code != 0 {
				t.Errorf("exit code %d, printed %q, want %q, stderr %q", code, out, tc.want, stderr)
			}
		})
	}
}

func TestNextVersion_RefusesMarkers(t *testing.T) {
	for _, tc := range []struct{ name, message, line string }{
		{"subject", "feat!: a\n", "feat!: a"},
		{"scope", "fix(scan)!: a\n", "fix(scan)!: a"},
		{"unknown type", "Feature!: a\n", "Feature!: a"},
		{"no text", "feat!:\n", "feat!:"},
		{"CRLF", "feat!: a\r\n", "feat!: a"},
		{"subject in a body", "fix: a\n\nfeat!: b\n", "feat!: b"},
		{"squashed", "fix: a (#1)\n\n* fix: a\n\n* feat!: b\n", "* feat!: b"},
		{"footer", "fix: a\n\nBREAKING CHANGE: b\n", "BREAKING CHANGE: b"},
		{"footer with CRLF", "fix: a\r\n\r\nBREAKING CHANGE: b\r\n", "BREAKING CHANGE: b"},
		{"other footer", "fix: a\n\nbreaking-Change: b", "breaking-Change: b"},
		{"merge", "Merge pull request #1 from a/b\n\nfeat(scan)!: a\n", "feat(scan)!: a"},
		{"footer in a merge", "Merge branch 'b'\n\nBreaking change: a\n", "Breaking change: a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := "This line asks for a major version, which is never released automatically: \"" + tc.line + "\"\n"
			for _, arg := range []string{"0.1.2", "--check"} {
				if out, stderr, code := nextVersion(t, []string{"feat: a\n", tc.message, "fix: b\n"}, arg); out != "" || stderr != want || code != 1 {
					t.Errorf("%s: exit code %d, printed %q, stderr %q", arg, code, out, stderr)
				}
			}
		})
	}
}

func TestNextVersion_RefusesArguments(t *testing.T) {
	for _, version := range []string{"", "1.2.3", "v0.1.0", "0.1", "0.1.2.3", "0.01.2", "0.1.02", "00.1.2", "0.1.x", "0.1.2-rc1", "0.1.2\n", "0.-1.2", "0.1.9999999999"} {
		if out, stderr, code := nextVersion(t, []string{"feat: a\n"}, version); out != "" || !strings.HasPrefix(stderr, "The version must look like 0.2.3") || code != 2 {
			t.Errorf("%q: exit code %d, printed %q, stderr %q", version, code, out, stderr)
		}
	}
	for _, args := range [][]string{nil, {"0.1.2", "--check"}} {
		if out, stderr, code := nextVersion(t, nil, args...); out != "" || !strings.HasPrefix(stderr, "usage: ") || code != 2 {
			t.Errorf("%q: exit code %d, printed %q, stderr %q", args, code, out, stderr)
		}
	}
}

func TestNextVersion_Check(t *testing.T) {
	good := []string{"Merge branch 'main' into b\n", "fix(scan): a\r\n\r\nbody\r\n"}
	for _, typ := range []string{"feat", "fix", "perf", "refactor", "revert", "chore", "docs", "test", "style", "ci", "build"} {
		good = append(good, typ+": a\n")
	}
	for _, messages := range [][]string{nil, good} {
		if out, stderr, code := nextVersion(t, messages, "--check"); out != "" || stderr != "" || code != 0 {
			t.Errorf("%q: exit code %d, printed %q, stderr %q", messages, code, out, stderr)
		}
	}
	for _, subject := range []string{"wip", "feature: a", "Feat: a", "feat:a", "feat: ", "feat(): a", "Merged a", ""} {
		if out, stderr, code := nextVersion(t, append(good, subject+"\r\n"), "--check"); out != "" ||
			!strings.HasPrefix(stderr, "This subject must be ") || !strings.HasSuffix(stderr, ": \""+subject+"\"\n") || code != 1 {
			t.Errorf("%q: exit code %d, printed %q, stderr %q", subject, code, out, stderr)
		}
	}
}
