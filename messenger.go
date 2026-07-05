package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// NOTE: Set the following:
//   (setq enable-local-variables :safe
//         enable-local-eval      nil)
// in .emacs.

const (
	version         = "0.5.0"
	managedDirName  = "tridactyl-emacsclient"
	maxContentBytes = 1 << 20
	// maxMessageBytes bounds a single incoming message so a hostile length
	// prefix can't force a huge allocation. It's well above any legitimate
	// message (content is capped at maxContentBytes, and even worst-case JSON
	// escaping of 1 MiB stays under this) and well below an OOM.
	maxMessageBytes = 8 << 20
	// maxTempFiles bounds how many pending edit files may accumulate in the
	// managed dir, so a client that spams `temp` (or leaves failed edits behind)
	// can't fill the tmpfs. Far above any realistic number of concurrent edits.
	maxTempFiles    = 64
	emacsclientPath = "/usr/bin/emacsclient"
)

// emacsclientEnv is the minimal environment forwarded to emacsclient. Anything
// Firefox exports that isn't on this list is dropped, so nothing unexpected can
// influence emacs. It covers connecting to the daemon socket (XDG_RUNTIME_DIR /
// TMPDIR), opening a GUI frame under X11 or Wayland, and text encoding.
var emacsclientEnv = []string{
	"HOME",
	"PATH",
	"XDG_RUNTIME_DIR",
	"TMPDIR",
	"DISPLAY",
	"WAYLAND_DISPLAY",
	"XAUTHORITY",
	"DBUS_SESSION_BUS_ADDRESS",
	"LANG",
	"LC_ALL",
	"LC_CTYPE",
}

type request struct {
	Cmd     string `json:"cmd"`
	Content string `json:"content,omitempty"`
	Command string `json:"command,omitempty"`
	File    string `json:"file,omitempty"`
}

type response struct {
	Cmd     string  `json:"cmd"`
	Version string  `json:"version,omitempty"`
	Content *string `json:"content,omitempty"`
	Code    *int    `json:"code,omitempty"`
	Error   string  `json:"error,omitempty"`
	Command *string `json:"command,omitempty"`
}

func intPtr(v int) *int { return &v }

func strPtr(v string) *string { return &v }

func main() {
	// A native messenger runs as the interactive user; running as root would
	// mean file ops and the emacsclient exec happen with privilege. Fail closed.
	if os.Geteuid() == 0 {
		fmt.Fprintln(os.Stderr, "tridactyl-emacsclient: refusing to run as root")
		os.Exit(1)
	}
	for {
		req, err := readMessage(os.Stdin)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			_ = writeMessage(os.Stdout, response{Cmd: "error", Code: intPtr(1), Error: err.Error()})
			return
		}

		if err := writeMessage(os.Stdout, handle(req)); err != nil {
			return
		}
	}
}

func readMessage(r io.Reader) (request, error) {
	var length uint32
	if err := binary.Read(r, binary.LittleEndian, &length); err != nil {
		return request{}, err
	}
	if length == 0 {
		return request{}, io.EOF
	}
	if length > maxMessageBytes {
		return request{}, fmt.Errorf("message too large: %d bytes", length)
	}

	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return request{}, err
	}

	var req request
	if err := json.Unmarshal(payload, &req); err != nil {
		return request{}, err
	}
	return req, nil
}

func writeMessage(w io.Writer, resp response) error {
	payload, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	if err := binary.Write(w, binary.LittleEndian, uint32(len(payload))); err != nil {
		return err
	}
	_, err = w.Write(payload)
	return err
}

func handle(req request) response {
	resp := response{Cmd: req.Cmd}

	switch req.Cmd {
	case "version":
		resp.Version = version
		resp.Code = intPtr(0)
	case "temp":
		name, err := writeTemp(req.Content)
		if err != nil {
			resp.Code = intPtr(2)
			resp.Error = err.Error()
			return resp
		}
		resp.Content = strPtr(name)
		resp.Code = intPtr(0)
	case "read":
		path, err := managedFilePath(req.File)
		if err != nil {
			resp.Code = intPtr(2)
			resp.Error = err.Error()
			return resp
		}
		data, err := readManagedFile(path)
		if err != nil {
			resp.Code = intPtr(2)
			resp.Error = err.Error()
			return resp
		}
		_ = os.Remove(path)
		text := string(data)
		resp.Content = &text
		resp.Code = intPtr(0)
	case "run":
		output, err := runEmacsclient(req.Command)
		resp.Command = &req.Command
		resp.Content = &output
		if err != nil {
			resp.Code = intPtr(exitStatus(err))
			resp.Error = err.Error()
		} else {
			resp.Code = intPtr(0)
		}
	default:
		resp.Code = intPtr(1)
		resp.Error = "unsupported command"
	}

	return resp
}

func managedDir() string {
	// Prefer $XDG_RUNTIME_DIR (a per-user, 0700 tmpfs wiped on logout) so that
	// edited textbox contents never touch persistent, world-visible /tmp.
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, managedDirName)
}

// readManagedFile opens path without following a final symlink (closing the
// window between managedFilePath's Lstat check and this open) and reads at most
// maxContentBytes, so an oversized file is rejected without being slurped whole
// into memory.
func readManagedFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxContentBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxContentBytes {
		return nil, errors.New("file too large")
	}
	return data, nil
}

// checkTempQuota refuses to create another temp file once maxTempFiles pending
// edit files already exist, bounding disk use without touching files that may
// belong to a concurrent edit.
func checkTempQuota(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	n := 0
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "tmp_edit_") && strings.HasSuffix(name, ".txt") {
			n++
		}
	}
	if n >= maxTempFiles {
		return errors.New("too many pending edit files")
	}
	return nil
}

func ensureManagedDir() (string, error) {
	dir := managedDir()

	// Create the leaf ourselves with os.Mkdir (not MkdirAll): if it succeeds the
	// directory is freshly made, owned by us and 0700, with no race window. Only
	// the single leaf is created; its parent ($XDG_RUNTIME_DIR or the system temp
	// dir) is expected to already exist.
	err := os.Mkdir(dir, 0o700)
	if err == nil {
		return dir, nil
	}
	if !errors.Is(err, os.ErrExist) {
		return "", err
	}

	// It already exists — since it may live in a shared, world-writable temp dir,
	// verify it's a real directory we own with no access for group or others
	// before trusting it (guards against a pre-created attacker directory).
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("managed directory cannot be a symlink: %s", dir)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("managed path is not a directory: %s", dir)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("managed directory must not be group/world accessible: %s", dir)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errors.New("cannot determine managed directory owner")
	}
	if int(st.Uid) != os.Getuid() {
		return "", fmt.Errorf("managed directory not owned by current user: %s", dir)
	}
	return dir, nil
}

func writeTemp(content string) (string, error) {
	if len(content) > maxContentBytes {
		return "", errors.New("content too large")
	}
	dir, err := ensureManagedDir()
	if err != nil {
		return "", err
	}
	if err := checkTempQuota(dir); err != nil {
		return "", err
	}
	pattern := "tmp_edit_*.txt"
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	defer f.Close()

	if err := f.Chmod(0o600); err != nil {
		return "", err
	}
	if _, err := f.WriteString(content); err != nil {
		return "", err
	}
	return f.Name(), nil
}

func managedFilePath(path string) (string, error) {
	if path == "" {
		return "", errors.New("missing file path")
	}

	dir, err := ensureManagedDir()
	if err != nil {
		return "", err
	}

	// filepath.Base reduces any input to a single leaf and filepath.Join then puts
	// it back under `dir`. Validate the leaf against the tmp_edit_*.txt template.
	base := filepath.Base(path)
	if !strings.HasPrefix(base, "tmp_edit_") || filepath.Ext(base) != ".txt" {
		return "", fmt.Errorf("unexpected file name: %s", path)
	}
	clean := filepath.Join(dir, base)

	info, err := os.Lstat(clean)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("symlinks are not allowed: %s", clean)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file: %s", clean)
	}
	// Redundant while the managed dir stays 0700 and user-owned, but a cheap
	// backstop (reuses the Lstat above): only ever act on a file we own.
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", errors.New("cannot determine file owner")
	}
	if int(st.Uid) != os.Getuid() {
		return "", fmt.Errorf("file not owned by current user: %s", clean)
	}

	return clean, nil
}
func runEmacsclient(command string) (string, error) {
	// Plain whitespace split, no shell and no quote/escape handling: the command
	// is only ever `editorcmd` (which for emacsclient uses no quoting) plus a
	// messenger-generated file path. Any quote/backslash is thus a literal
	// character in a token, which the checks below reject.
	argv := strings.Fields(command)
	if len(argv) == 0 {
		return "", errors.New("empty command")
	}

	exe, err := resolveEmacsclient(argv[0])
	if err != nil {
		return "", err
	}
	args, err := validateEmacsclientArgs(argv[1:])
	if err != nil {
		return "", err
	}

	cmd := exec.Command(exe, args...)
	cmd.Env = scrubbedEnv()
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	err = cmd.Run()
	return output.String(), err
}

// scrubbedEnv returns only the emacsclientEnv allowlist entries that are set,
// so emacsclient (and the daemon frame it spawns) never sees the rest of
// Firefox's inherited environment.
func scrubbedEnv() []string {
	env := make([]string, 0, len(emacsclientEnv))
	for _, name := range emacsclientEnv {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

func resolveEmacsclient(candidate string) (string, error) {
	exe := candidate
	if exe != emacsclientPath {
		return "", fmt.Errorf("only %s is allowed, got %q", emacsclientPath, candidate)
	}
	info, err := os.Stat(exe)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("configured emacsclient path is a directory: %s", exe)
	}
	return exe, nil
}

func validateEmacsclientArgs(args []string) ([]string, error) {
	validated := make([]string, 0, len(args))
	fileCount := 0

	for i := range len(args) {
		arg := args[i]
		switch {
		case arg == "-c" || arg == "--create-frame":
			validated = append(validated, arg)
		case arg == "-n" || arg == "--no-wait":
			return nil, errors.New("emacsclient must wait for editing to finish")
		case arg == "-e" || arg == "--eval":
			return nil, errors.New("emacsclient eval mode is not allowed")
		case arg == "-a" || arg == "--alternate-editor":
			return nil, errors.New("alternate editor is not allowed")
		case arg == "-s" || arg == "--socket-name":
			return nil, errors.New("custom socket name is not allowed")
		case isPositionArg(arg):
			validated = append(validated, arg)
		case strings.HasPrefix(arg, "-"):
			return nil, fmt.Errorf("unsupported emacsclient flag: %s", arg)
		default:
			path, err := managedFilePath(arg)
			if err != nil {
				return nil, err
			}
			validated = append(validated, path)
			fileCount++
		}
	}

	if fileCount != 1 {
		return nil, errors.New("expected exactly one managed file argument")
	}

	return validated, nil
}

func isPositionArg(arg string) bool {
	if !strings.HasPrefix(arg, "+") || len(arg) == 1 {
		return false
	}
	line, col, hasCol := strings.Cut(arg[1:], ":")
	if !isAllDigits(line) {
		return false
	}
	if !hasCol {
		return true
	}
	return isAllDigits(col)
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func exitStatus(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return 1
}
