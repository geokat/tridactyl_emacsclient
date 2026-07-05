//go:build roottest

// Opt-in privilege-dependent tests. These are excluded from a normal `go test`
// and only build under the `roottest` tag. They must run as root (so they can
// create fixtures owned by another user) and drop back to the invoking user via
// SUDO_UID/SUDO_GID, so run them with:
//
//	sudo go test -tags roottest -run TestRootOnly -v
//
// They exercise the branches the black-box suite can't reach unprivileged:
//   - the euid==0 root guard
//   - ensureManagedDir rejecting a managed dir owned by another user
//   - managedFilePath rejecting a managed file owned by another user
//
// This file shares the main_test package with messenger_test.go and reuses its
// response type and code()/content() helpers.
package main_test

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestRootOnly(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("must run as root: sudo go test -tags roottest -run TestRootOnly")
	}
	uid, gid, ok := unprivIDs()
	if !ok {
		t.Skip("need SUDO_UID/SUDO_GID (invoke via sudo) to drop privileges")
	}

	base, err := os.MkdirTemp("", "roottest")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(base)
	// base must be traversable by the unprivileged child so it can exec the
	// binary and reach the fixture dirs beneath it.
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := buildMessenger(t, base)

	t.Run("root-guard-refuses", func(t *testing.T) {
		xdg := mkdirAs(t, base, "rg", 0o755, -1, -1)
		stdout, stderr, err := runRaw(t, bin, nil, xdg, msgBytes(map[string]any{"cmd": "version"}))
		if err == nil {
			t.Errorf("messenger ran as root; want non-zero exit. stdout=%q", stdout)
		}
		if !strings.Contains(stderr, "refusing to run as root") {
			t.Errorf("stderr = %q, want the root refusal message", stderr)
		}
	})

	t.Run("managed-dir-foreign-owner", func(t *testing.T) {
		// xdg owned by the unprivileged user so the messenger can traverse it...
		xdg := mkdirAs(t, base, "fd", 0o700, uid, gid)
		// ...but the managed dir itself is left owned by root.
		md := filepath.Join(xdg, "tridactyl-emacsclient")
		if err := os.Mkdir(md, 0o700); err != nil {
			t.Fatal(err)
		}
		r := callAs(t, bin, uid, gid, xdg, map[string]any{"cmd": "temp", "content": "x"})
		if code(t, r) != 2 || !strings.Contains(r.Error, "not owned by current user") {
			t.Errorf("root-owned managed dir accepted: %+v", r)
		}
	})

	t.Run("managed-file-foreign-owner", func(t *testing.T) {
		xdg := mkdirAs(t, base, "ff", 0o700, uid, gid)
		// Managed dir is valid (owned by the unprivileged user)...
		md := filepath.Join(xdg, "tridactyl-emacsclient")
		if err := os.Mkdir(md, 0o700); err != nil {
			t.Fatal(err)
		}
		chownMode(t, md, uid, gid, 0o700)
		// ...but a managed file inside it is owned by root.
		f := filepath.Join(md, "tmp_edit_x.txt")
		if err := os.WriteFile(f, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		r := callAs(t, bin, uid, gid, xdg, map[string]any{"cmd": "read", "file": f})
		if code(t, r) != 2 || !strings.Contains(r.Error, "file not owned by current user") {
			t.Errorf("root-owned managed file accepted: %+v", r)
		}
	})
}

// --- helpers --------------------------------------------------------------

func unprivIDs() (uid, gid int, ok bool) {
	us, gs := os.Getenv("SUDO_UID"), os.Getenv("SUDO_GID")
	if us == "" || gs == "" {
		return 0, 0, false
	}
	uid, err1 := strconv.Atoi(us)
	gid, err2 := strconv.Atoi(gs)
	if err1 != nil || err2 != nil || uid == 0 {
		return 0, 0, false
	}
	return uid, gid, true
}

// buildMessenger builds the messenger source into dir and returns the binary
// path. It builds outside the module (cmd.Dir = dir, no go.mod) as a single
// file so the resulting binary is world-executable for the dropped child.
func buildMessenger(t *testing.T, dir string) string {
	t.Helper()
	src := os.Getenv("MESSENGER_SRC")
	if src == "" {
		src = "messenger.go"
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "messenger_src.go"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", "messenger", "messenger_src.go")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build messenger: %v: %s", err, out)
	}
	bin := filepath.Join(dir, "messenger")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// mkdirAs creates base/name with the given mode, optionally chowning it (pass
// uid/gid of -1 to skip), and returns the path.
func mkdirAs(t *testing.T, base, name string, mode os.FileMode, uid, gid int) string {
	t.Helper()
	p := filepath.Join(base, name)
	if err := os.Mkdir(p, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	if uid >= 0 {
		if err := os.Chown(p, uid, gid); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func chownMode(t *testing.T, path string, uid, gid int, mode os.FileMode) {
	t.Helper()
	if err := os.Chown(path, uid, gid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func msgBytes(m map[string]any) []byte {
	b, _ := json.Marshal(m)
	return b
}

func childEnv(xdg string) []string {
	return []string{"XDG_RUNTIME_DIR=" + xdg, "HOME=/tmp", "PATH=/usr/bin:/bin"}
}

func credFor(uid, gid int) *syscall.Credential {
	return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
}

// callAs runs the messenger as the given uid/gid and returns the parsed reply.
func callAs(t *testing.T, bin string, uid, gid int, xdg string, msg map[string]any) response {
	t.Helper()
	var in bytes.Buffer
	body := msgBytes(msg)
	_ = binary.Write(&in, binary.LittleEndian, uint32(len(body)))
	in.Write(body)

	cmd := exec.Command(bin)
	cmd.Stdin = &in
	cmd.Env = childEnv(xdg)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: credFor(uid, gid)}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("messenger (uid %d) exited with error: %v", uid, err)
	}
	if len(out) < 4 {
		t.Fatalf("short response: %q", out)
	}
	n := binary.LittleEndian.Uint32(out[:4])
	var r response
	if err := json.Unmarshal(out[4:4+n], &r); err != nil {
		t.Fatalf("bad response json: %v (%q)", err, out)
	}
	return r
}

// runRaw runs the messenger (optionally with a credential) and returns its raw
// stdout, stderr, and exit error — used for the root guard, which exits without
// writing a framed response.
func runRaw(t *testing.T, bin string, cred *syscall.Credential, xdg string, body []byte) (string, string, error) {
	t.Helper()
	var in bytes.Buffer
	_ = binary.Write(&in, binary.LittleEndian, uint32(len(body)))
	in.Write(body)

	cmd := exec.Command(bin)
	cmd.Stdin = &in
	cmd.Env = childEnv(xdg)
	if cred != nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}
