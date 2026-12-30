// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// Recovery restores the previous files only on a verdict about the stack's
// content. A guard that could not read something hasn't reached one, so the
// journal stays pending and the next attempt decides.

// readFailStack is a stack whose accepted update is still journaled as applying,
// plus the files its compose file needs that the update didn't write.
type readFailStack struct {
	compose string
	files   map[string]string
	links   map[string]string
	// locked is made unreadable (a file) or unsearchable (a directory) for the
	// first recovery.
	locked string
}

func (s readFailStack) build(t *testing.T) (stacks, state string) {
	t.Helper()
	_, stacks, state = crashAppliedCompose(t, s.compose, false)
	app := filepath.Join(stacks, "app")
	for name, content := range s.files {
		covWrite(t, filepath.Join(app, name), content)
	}
	for name, target := range s.links {
		if err := os.Symlink(target, filepath.Join(app, name)); err != nil {
			t.Fatal(err)
		}
	}
	return stacks, state
}

// lockPath takes every permission off path and returns what gives them back.
func lockPath(t *testing.T, path string) (unlock func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its permission bits are")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	unlock = func() {
		if err := os.Chmod(path, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(path, info.Mode().Perm()) })
	return unlock
}

// requireOneBlockedError checks that a recovery that restored nothing logged
// one error, the one that says why, with the operation id, and did not call it
// a partial rollback.
func requireOneBlockedError(t *testing.T, state, logs, why string) {
	t.Helper()
	ops := opDirs(t, state)
	if len(ops) != 1 {
		t.Fatalf("op dirs = %v, want the pending one", ops)
	}
	var errs []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "level=ERROR") {
			errs = append(errs, line)
		}
	}
	if len(errs) != 1 || !strings.Contains(errs[0], why) || !strings.Contains(errs[0], "op="+filepath.Base(ops[0])) {
		t.Fatalf("want one error line with %q and op=%s:\n%s", why, filepath.Base(ops[0]), logs)
	}
	if strings.Contains(logs, "partly rolled back") {
		t.Fatalf("nothing was restored, but it was reported as partly rolled back:\n%s", logs)
	}
}

const (
	readFailService   = "services:\n  b:\n    image: b\n"
	readFailIncluding = "name: app\ninclude:\n  - inc/other.yaml\nservices:\n  a:\n    image: new\n"
)

func TestRecoveryDoesNotRestoreWhenTheGuardCouldNotRead(t *testing.T) {
	for name, tc := range map[string]readFailStack{
		"override file, read for the project name": {
			compose: guardNewCompose,
			files:   map[string]string{"compose.override.yaml": readFailService},
			locked:  "compose.override.yaml",
		},
		"included file, read by compose-go": {
			compose: "name: app\ninclude:\n  - inc/other.yaml\nservices:\n  a:\n    image: new\n",
			files:   map[string]string{"inc/other.yaml": readFailService},
			locked:  "inc/other.yaml",
		},
		"extends file, read by compose-go": {
			compose: "name: app\nservices:\n  a:\n    extends:\n      file: base.yaml\n      service: b\n",
			files:   map[string]string{"base.yaml": readFailService},
			locked:  "base.yaml",
		},
		"default env file": {
			compose: guardNewCompose,
			files:   map[string]string{".env": "A=1\n"},
			locked:  ".env",
		},
		"the stack's .env.drydock": {
			compose: guardNewCompose,
			files:   map[string]string{".env.drydock": "A=1\n"},
			locked:  ".env.drydock",
		},
		".env.drydock that can't be looked up": {
			compose: "name: app\nservices:\n  a:\n    image: ${IMG:?set IMG}\n",
			files:   map[string]string{"locked/env": "IMG=new\n"},
			links:   map[string]string{".env.drydock": "locked/env"},
			locked:  "locked",
		},
		"env_file in a directory that can't be searched": {
			compose: "name: app\nservices:\n  a:\n    image: new\n    env_file: locked/a.env\n",
			files:   map[string]string{"locked/a.env": "A=1\n"},
			locked:  "locked",
		},
		"default override file that can't be looked up": {
			compose: guardNewCompose,
			files:   map[string]string{"locked/o.yaml": readFailService},
			links:   map[string]string{"compose.override.yaml": "locked/o.yaml"},
			locked:  "locked",
		},
		// compose-go drops this failed lookup and fails on the variable.
		"included project's .env that can't be looked up": {
			compose: readFailIncluding,
			files:   map[string]string{"inc/other.yaml": "services:\n  b:\n    image: ${IMG:?set}\n", "locked/env": "IMG=b\n"},
			links:   map[string]string{"inc/.env": "../locked/env"},
			locked:  "locked",
		},
	} {
		t.Run(name, func(t *testing.T) {
			stacks, state := tc.build(t)
			unlock := lockPath(t, filepath.Join(stacks, "app", tc.locked))
			calls := useRealRecoveryGuard(t)
			logs := captureWarnings(t)

			cm := recoverGuardStacks(stacks, state)

			if *calls != 1 {
				t.Fatalf("the guard ran %d times, want once:\n%s", *calls, logs)
			}
			requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
			requireStackFile(t, stacks, "conf/extra.txt", "created\n")
			if len(opDirs(t, state)) != 1 || !strings.Contains(logs.String(), "could not decide") {
				t.Fatalf("want the journal pending and a log that says why, op dirs %v:\n%s", opDirs(t, state), logs)
			}
			if err := cm.checkTxnPending(pwKey(t, cm, "app")); err == nil {
				t.Fatal("the stack takes operations over an update nothing has decided")
			}
			requireOneBlockedError(t, state, logs.String(), "the compose input guard could not check")

			unlock()
			logs.Reset()
			recoverGuardStacks(stacks, state)

			requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
			requireRetired(t, state, logs, "kept as they are")
		})
	}
}

// A restore cut off after its move aside leaves the file absent. When recovery
// can't put it back, it restores nothing and says why once.
func TestRecoveryThatCantPutBackAStrandedFileSaysWhyOnce(t *testing.T) {
	_, stacks, state := crashAppliedCompose(t, guardNewCompose, false)
	opDir, j := readTxnJournal(t, state)
	op := filepath.Base(opDir)
	i := slices.IndexFunc(j.Changes, func(c stackChange) bool { return c.Rel == "conf/keep.txt" })
	if i < 0 {
		t.Fatalf("changes = %v, want conf/keep.txt", j.Changes)
	}
	app := filepath.Join(stacks, "app")
	covWrite(t, filepath.Join(app, j.Changes[i].Restore), "old keep\n")
	if err := os.Rename(filepath.Join(app, "conf", "keep.txt"), filepath.Join(app, "conf", displacedName(op, i))); err != nil {
		t.Fatal(err)
	}
	setLinkat(t, func(int, string, int, string, int) error { return unix.EIO })
	logs := captureWarnings(t)

	cm := recoverGuardStacks(stacks, state)

	requireOneBlockedError(t, state, logs.String(), "putting a displaced compose stack file back failed")
	if err := cm.checkTxnPending(pwKey(t, cm, "app")); err == nil {
		t.Fatal("the stack takes operations over an update nothing has decided")
	}
}

// A link the guard can't read is a failed read like any other: the override it
// names is left out of the load, so that load is no verdict.
func TestRecoveryDoesNotDecidePastALinkItCouldNotRead(t *testing.T) {
	stacks, state := readFailStack{
		compose: guardNewCompose,
		files:   map[string]string{"o.yaml": readFailService},
		links:   map[string]string{"compose.override.yaml": "o.yaml"},
	}.build(t)
	orig := guardReadlink
	t.Cleanup(func() { guardReadlink = orig })
	guardReadlink = func(*os.Root, string) (string, error) {
		return "", &os.PathError{Op: "readlinkat", Path: "compose.override.yaml", Err: syscall.EIO}
	}
	useRealRecoveryGuard(t)
	logs := captureWarnings(t)

	recoverGuardStacks(stacks, state)

	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	if len(opDirs(t, state)) != 1 || !strings.Contains(logs.String(), "could not decide: readlinkat compose.override.yaml: input/output error") {
		t.Fatalf("want the journal pending and a log that says why, op dirs %v:\n%s", opDirs(t, state), logs)
	}

	guardReadlink = orig
	logs.Reset()
	recoverGuardStacks(stacks, state)

	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	requireRetired(t, state, logs, "kept as they are")
}

// The agent looks .env.drydock up before it starts the confined loader. When
// that lookup fails the loader isn't told of the file, so its answer, decided
// or not, decides nothing.
func TestRecoveryDoesNotDecideWhenTheEnvFileCantBeLookedUpForTheLoader(t *testing.T) {
	r, state := crashedUnderSandbox(t, `exit 1`)
	plan, err := json.Marshal(ComposeLoadPlan{ProjectDir: r.stack, Files: []string{r.composeFile()}})
	if err != nil {
		t.Fatal(err)
	}
	covWrite(t, filepath.Join(r.stack, "locked", "env"), "A=1\n")
	if err := os.Symlink("locked/env", filepath.Join(r.stack, ".env.drydock")); err != nil {
		t.Fatal(err)
	}
	unlock := lockPath(t, filepath.Join(r.stack, "locked"))
	useRealRecoveryGuard(t)
	logs := captureWarnings(t)

	for _, answer := range []string{
		`{"plan":` + string(plan) + `,"undecided":false}`,
		`{"refusal":"refusing compose input: the reason","undecided":false}`,
	} {
		r.loader(t, "printf '%s' '"+answer+"'")
		logs.Reset()

		r.cm.RecoverComposeTxns()

		requireStackFile(t, r.stacks, "compose.yaml", guardNewCompose)
		if len(opDirs(t, state)) != 1 || !strings.Contains(logs.String(), "could not decide") || !strings.Contains(logs.String(), "permission denied") {
			t.Fatalf("answer %s: want the journal pending on the failed lookup, op dirs %v:\n%s", answer, opDirs(t, state), logs)
		}
	}

	// Once the file can be looked up, the loader's verdict is taken.
	unlock()
	logs.Reset()
	r.cm.RecoverComposeTxns()

	requireStackFile(t, r.stacks, "compose.yaml", "services: {}\n")
	requireRetired(t, state, logs, "refused by the compose input guard")
}

// An included project's .env can name a file the guard refuses. While it can't
// be looked up, the guard sees only the harmless default and must not accept it.
func TestRecoveryDoesNotAcceptPastAnIncludedEnvFile(t *testing.T) {
	stacks, state := readFailStack{
		compose: readFailIncluding,
		files: map[string]string{
			"inc/other.yaml": "services:\n  b:\n    image: b\n    env_file: ${EF:-ok.env}\n",
			"inc/ok.env":     "A=1\n",
			"locked/env":     "EF=/etc/hosts\n",
		},
		links: map[string]string{"inc/.env": "../locked/env"},
	}.build(t)
	unlock := lockPath(t, filepath.Join(stacks, "app", "locked"))
	useRealRecoveryGuard(t)
	logs := captureWarnings(t)

	recoverGuardStacks(stacks, state)

	requireStackFile(t, stacks, "compose.yaml", readFailIncluding)
	requireStackFile(t, stacks, "conf/keep.txt", "new keep\n")
	if len(opDirs(t, state)) != 1 || !strings.Contains(logs.String(), "could not decide") {
		t.Fatalf("want the journal pending and a log that says why, op dirs %v:\n%s", opDirs(t, state), logs)
	}

	unlock()
	logs.Reset()
	recoverGuardStacks(stacks, state)

	requireStackFile(t, stacks, "compose.yaml", guardOldCompose)
	requireStackFile(t, stacks, "conf/keep.txt", "old keep\n")
	requireRetired(t, state, logs, "revision is refused by the compose input guard")
}

// Looking for an included project's .env changes nothing when there is none, or
// when it can be read.
func TestIncludedEnvFileLookupLeavesThePlanAlone(t *testing.T) {
	for name, extra := range map[string]map[string]string{
		"no .env":         {"inc/other.yaml": readFailService},
		"a readable .env": {"inc/other.yaml": "services:\n  b:\n    image: ${IMG:?set}\n", "inc/.env": "IMG=b\n"},
	} {
		t.Run(name, func(t *testing.T) {
			cm, stack, _ := guardFixture(t, readFailIncluding, extra)

			plan, err := cm.guardComposeInputs(t.Context(), guardReq(), cm.buildEnv(), func([]string) (string, error) {
				return "app", nil
			})

			if err != nil || plan.unread != nil {
				t.Fatalf("plan %+v, err %v, want a plan from reads that all succeeded", plan, err)
			}
			if want := []string{filepath.Join(stack, "compose.yaml")}; !slices.Equal(plan.files, want) || len(plan.envFiles) != 0 {
				t.Fatalf("files %v, env files %v, want %v and none", plan.files, plan.envFiles, want)
			}
		})
	}
}

// A file that isn't there, a path that ends at a file, or a name no file can
// have is what the content says, not a failed read: the refused revision is
// restored.
func TestRecoveryStillRestoresWhenAReferenceDoesNotResolve(t *testing.T) {
	for name, compose := range map[string]string{
		"missing include":      "name: app\ninclude:\n  - inc/missing.yaml\nservices:\n  a:\n    image: new\n",
		"include below a file": "name: app\ninclude:\n  - compose.yaml/x.yaml\nservices:\n  a:\n    image: new\n",
		"NUL in an env_file":   "name: app\nservices:\n  a:\n    image: new\n    env_file: \"a\\0b\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, stacks, state := crashAppliedCompose(t, compose, false)
			useRealRecoveryGuard(t)
			logs := captureWarnings(t)

			recoverGuardStacks(stacks, state)

			requireStackFile(t, stacks, "compose.yaml", guardOldCompose)
			requireRetired(t, state, logs, "revision is refused by the compose input guard")
		})
	}
}

// The loader says whether it reached a verdict, and recovery acts only on an
// answer that says it did. One without the field is from an older loader.
func TestRecoveryTakesOnlyADecidedLoaderAnswer(t *testing.T) {
	const refusal = `{"refusal":"refusing compose input: the reason"`
	for name, tc := range map[string]struct {
		field            string
		refused, pending bool
	}{
		"a decided refusal":               {`,"undecided":false}`, true, false},
		"a refusal after a failed read":   {`,"undecided":true}`, true, true},
		"a refusal that doesn't say":      {`}`, true, true},
		"a plan made after a failed read": {`,"undecided":true}`, false, true},
		"a plan that doesn't say":         {`}`, false, true},
		"a decided plan":                  {`,"undecided":false}`, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			r, state := crashedUnderSandbox(t, `exit 1`)
			answer := refusal
			if !tc.refused {
				plan, err := json.Marshal(ComposeLoadPlan{ProjectDir: r.stack, Files: []string{r.composeFile()}})
				if err != nil {
					t.Fatal(err)
				}
				answer = `{"plan":` + string(plan)
			}
			r.loader(t, "printf '%s' '"+answer+tc.field+"'")
			useRealRecoveryGuard(t)
			logs := captureWarnings(t)

			r.cm.RecoverComposeTxns()

			switch {
			case tc.pending:
				requireStackFile(t, r.stacks, "compose.yaml", guardNewCompose)
				if len(opDirs(t, state)) != 1 || !strings.Contains(logs.String(), "could not decide") {
					t.Fatalf("want the journal pending, op dirs %v:\n%s", opDirs(t, state), logs)
				}
			case tc.refused:
				requireStackFile(t, r.stacks, "compose.yaml", "services: {}\n")
				requireRetired(t, state, logs, "refused by the compose input guard")
			default:
				requireStackFile(t, r.stacks, "compose.yaml", guardNewCompose)
				requireRetired(t, state, logs, "kept as they are")
			}
		})
	}
}

// The loader marks what it concluded past a failed read, and only that.
func TestRunComposeLoadMarksAFailedRead(t *testing.T) {
	for name, tc := range map[string]struct {
		files     map[string]string
		locked    string
		undecided bool
		refused   bool
	}{
		"everything read":                          {nil, "", false, false},
		"a verdict on the files":                   {map[string]string{"compose.yaml": "name: app\nservices:\n  a:\n    image: a\n    env_file: /etc/hosts\n"}, "", false, true},
		"a missing include":                        {map[string]string{"compose.yaml": "name: app\ninclude: [missing.yaml]\n"}, "", false, true},
		"a compose file that can't be read":        {nil, "compose.yaml", true, true},
		"an override file that can't be looked up": {map[string]string{"locked/o.yaml": readFailService}, "locked", true, true},
	} {
		t.Run(name, func(t *testing.T) {
			cm, stack, _ := guardFixture(t, guardNewCompose, tc.files)
			if name == "an override file that can't be looked up" {
				if err := os.Symlink("locked/o.yaml", filepath.Join(stack, "compose.override.yaml")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.locked != "" {
				lockPath(t, filepath.Join(stack, tc.locked))
			}
			resp, err := RunComposeLoad(t.Context(), loadRequestJSON(t, ComposeLoadRequest{StacksDir: cm.stacksDir, StackDir: "app", ProjectName: "p"}), []string{"PATH=/usr/bin"})
			if err != nil {
				t.Fatal(err)
			}
			if (resp.Refusal != "") != tc.refused || resp.Undecided == nil || *resp.Undecided != tc.undecided {
				t.Fatalf("response = %+v (undecided %v), want refused %v, undecided %v", resp, resp.Undecided, tc.refused, tc.undecided)
			}
		})
	}
}

// A stack directory swapped between recovery opening it and the guard loading
// it says nothing about the files: no load runs and the journal stays pending.
func TestRecoveryDoesNotLoadASwappedStackDirectory(t *testing.T) {
	_, stacks, state := crashAppliedCompose(t, guardNewCompose, false)
	app := filepath.Join(stacks, "app")
	moved := app + ".moved"
	orig, load := recoveryGuard, guardInputs
	t.Cleanup(func() { recoveryGuard, guardInputs = orig, load })
	loads := 0
	guardInputs = func(cm *ComposeManager, ctx context.Context, req ComposeRequest, env []string, pin *os.File, nameFor composeNameFor) (*composePlan, error) {
		loads++
		return load(cm, ctx, req, env, pin, nameFor)
	}
	recoveryGuard = func(cm *ComposeManager, own string, pin *os.File) error {
		if err := os.Rename(app, moved); err != nil {
			t.Fatal(err)
		}
		covWrite(t, filepath.Join(app, "compose.yaml"), guardOldCompose)
		return cm.guardInterrupted(own, pin)
	}
	logs := captureWarnings(t)

	cm := recoverGuardStacks(stacks, state)

	if loads != 0 {
		t.Fatalf("the guard loaded a stack %d times, want none:\n%s", loads, logs)
	}
	requireStackFile(t, stacks, "compose.yaml", guardOldCompose)
	if got := readText(t, filepath.Join(moved, "conf", "keep.txt")); got != "new keep\n" {
		t.Fatalf("the moved stack's conf/keep.txt = %q, want it left as it was", got)
	}
	if len(opDirs(t, state)) != 1 || !strings.Contains(logs.String(), "could not decide: ") || !strings.Contains(logs.String(), "directory changed") {
		t.Fatalf("want the journal pending, op dirs %v:\n%s", opDirs(t, state), logs)
	}
	if err := cm.checkTxnPending(pwKey(t, cm, "app")); err == nil {
		t.Fatal("the stack takes operations over an update nothing has decided")
	}
}

// Some of the guard's lookups drop an error and go on to accept what is left.
func TestRecoveryDoesNotTakeAPlanMadePastAFailedRead(t *testing.T) {
	_, stacks, state := crashAppliedCompose(t, guardNewCompose, false)
	useRealRecoveryGuard(t)
	load := guardInputs
	guardInputs = func(cm *ComposeManager, ctx context.Context, req ComposeRequest, env []string, pin *os.File, nameFor composeNameFor) (*composePlan, error) {
		plan, err := load(cm, ctx, req, env, pin, nameFor)
		markUnread(plan, err, syscall.EIO)
		return plan, err
	}
	t.Cleanup(func() { guardInputs = load })
	logs := captureWarnings(t)

	recoverGuardStacks(stacks, state)

	requireStackFile(t, stacks, "compose.yaml", guardNewCompose)
	if len(opDirs(t, state)) != 1 || !strings.Contains(logs.String(), "could not decide: input/output error") {
		t.Fatalf("want the journal pending, op dirs %v:\n%s", opDirs(t, state), logs)
	}
}

// What counts as a failed read. Anything the files themselves could cause
// doesn't.
func TestReadFailed(t *testing.T) {
	for err, want := range map[error]bool{
		nil:                    false,
		errOutsideComposeStack: false,
		&os.PathError{Op: "open", Path: "x", Err: syscall.ENOENT}:            false,
		&os.PathError{Op: "open", Path: "x", Err: syscall.ELOOP}:             false,
		&os.PathError{Op: "open", Path: "x", Err: syscall.ENOTDIR}:           false,
		&os.PathError{Op: "read", Path: "x", Err: syscall.EISDIR}:            false,
		&os.PathError{Op: "open", Path: "x", Err: syscall.ENAMETOOLONG}:      false,
		&os.PathError{Op: "stat", Path: "x", Err: syscall.EINVAL}:            false,
		&os.PathError{Op: "open", Path: "x", Err: syscall.ENXIO}:             false,
		&os.PathError{Op: "open", Path: "x", Err: syscall.EOPNOTSUPP}:        false,
		&os.PathError{Op: "open", Path: "x", Err: syscall.EACCES}:            true,
		&os.PathError{Op: "open", Path: "x", Err: syscall.EMFILE}:            true,
		&os.PathError{Op: "read", Path: "x", Err: syscall.EIO}:               true,
		&os.PathError{Op: "open", Path: "x", Err: syscall.ENOMEM}:            true,
		fmt.Errorf("load: %w", errors.Join(errors.New("a"), syscall.ESTALE)): true,
	} {
		if got := readFailed(err); got != want {
			t.Errorf("readFailed(%v) = %v, want %v", err, got, want)
		}
	}
}
