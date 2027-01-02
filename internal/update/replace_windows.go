//go:build windows

package update

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const (
	updateJournalName = "jms-update.json"
	updateResultName  = "jms-update-result.json"
	helperEnv         = "JMS_UPDATE_TRANSACTION"
)

type updateTransaction struct {
	Version    string   `json:"version"`
	ParentPID  int      `json:"parent_pid"`
	Targets    []string `json:"targets"`
	Payload    string   `json:"payload"`
	Helper     string   `json:"helper"`
	PayloadSum string   `json:"payload_sha256"`
}

type updateResult struct {
	Version string `json:"version"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
}

func updatePaths() (state, journal string, err error) {
	state, err = stateDir("")
	if err != nil {
		return "", "", err
	}
	return state, filepath.Join(state, updateJournalName), nil
}

func readJSON(path string, dst any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func writeJSONAtomic(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".jms-json-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func sumBytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func windowsTargets(executable string) ([]string, error) {
	current, err := filepath.Abs(executable)
	if err != nil {
		return nil, err
	}
	current = filepath.Clean(current)
	dir := filepath.Dir(current)
	targets := []string{current}
	receipt, err := readInstallReceipt(dir)
	if errors.Is(err, os.ErrNotExist) {
		return targets, nil
	}
	if err != nil {
		return nil, err
	}
	targets = targets[:0]
	add := func(name string) error {
		if filepath.Dir(name) != "." {
			return fmt.Errorf("installation receipt names a path outside its directory")
		}
		p := filepath.Join(dir, name)
		info, err := os.Lstat(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("installation entry %s is not a regular file", p)
		}
		targets = append(targets, p)
		return nil
	}
	if err := add(receipt.Binary); err != nil {
		return nil, err
	}
	for _, alias := range receipt.Aliases {
		if err := add(alias); err != nil {
			return nil, err
		}
	}
	foundCurrent := false
	for _, p := range targets {
		if strings.EqualFold(p, current) {
			foundCurrent = true
		}
	}
	if !foundCurrent {
		return nil, fmt.Errorf("running executable is not one of the files owned by this installation")
	}
	return targets, nil
}

func randomID() (string, error) {
	data := make([]byte, 12)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return hex.EncodeToString(data), nil
}

// applyBinary stages the verified executable and starts a helper that runs
// after this process exits. Windows locks running images, so replacing them
// while jms update itself is still running is not reliable.
func applyBinary(executable, goos string, binary []byte, workdir, version string) error {
	_ = goos
	targets, err := windowsTargets(executable)
	if err != nil {
		return err
	}
	state := filepath.Dir(workdir)
	journal := filepath.Join(state, updateJournalName)
	if _, err := os.Stat(journal); err == nil {
		return fmt.Errorf("another jms update transaction is pending; run jms again to finish it")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	id, err := randomID()
	if err != nil {
		return err
	}
	txDir := filepath.Join(state, "tx-"+id)
	if err := os.MkdirAll(txDir, 0o700); err != nil {
		return err
	}
	payload := filepath.Join(txDir, "payload.exe")
	helper := filepath.Join(txDir, "helper.exe")
	if err := os.WriteFile(payload, binary, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(helper, binary, 0o700); err != nil {
		return err
	}
	tx := updateTransaction{
		Version: version, ParentPID: os.Getpid(), Targets: targets,
		Payload: payload, Helper: helper, PayloadSum: sumBytes(binary),
	}
	if err := writeJSONAtomic(journal, &tx); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(state, updateResultName))
	cmd := exec.Command(helper)
	cmd.Env = append(os.Environ(), helperEnv+"="+journal)
	cmd.Dir = txDir
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
	}
	if err := cmd.Start(); err != nil {
		_ = os.Remove(journal)
		return fmt.Errorf("start update helper: %w", err)
	}
	// Record the helper before this parent returns. A new jms invocation can
	// then distinguish a starting helper from a crashed one without racing on
	// the helper's own first write.
	_ = os.WriteFile(filepath.Join(txDir, "helper.pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
	_ = cmd.Process.Release()
	return nil
}

// RunHelperFromEnvironment runs the post-exit replacement when this process was
// started by an update transaction. main calls it before normal CLI startup.
func RunHelperFromEnvironment() (bool, error) {
	journal := os.Getenv(helperEnv)
	if journal == "" {
		return false, nil
	}
	resume := os.Getenv("JMS_UPDATE_RESUME") != ""
	return true, runTransaction(journal, resume)
}

func waitForProcess(pid int, timeout time.Duration) error {
	if pid <= 0 {
		return fmt.Errorf("invalid parent process id")
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return nil // The parent exited before the helper opened its handle.
	}
	defer windows.CloseHandle(handle)
	event, err := windows.WaitForSingleObject(handle, uint32(timeout/time.Millisecond))
	if event == windows.WAIT_OBJECT_0 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("wait for the running jms process: %w", err)
	}
	return fmt.Errorf("timed out waiting for the running jms process to exit")
}

func runTransaction(journal string, resume bool) error {
	var tx updateTransaction
	if err := readJSON(journal, &tx); err != nil {
		return fmt.Errorf("read update transaction: %w", err)
	}
	txDir := filepath.Dir(tx.Payload)
	_ = os.WriteFile(filepath.Join(txDir, "helper.pid"), []byte(strconv.Itoa(os.Getpid())), 0o600)
	defer os.Remove(filepath.Join(txDir, "helper.pid"))
	result := updateResult{Version: tx.Version, OK: true}
	var runErr error
	if !resume {
		if runErr = waitForProcess(tx.ParentPID, 60*time.Second); runErr == nil {
			runErr = applyTransaction(&tx)
		}
	} else {
		runErr = applyTransaction(&tx)
	}
	if runErr != nil {
		result.OK = false
		result.Error = runErr.Error()
	}
	state := filepath.Dir(journal)
	writeErr := writeJSONAtomic(filepath.Join(state, updateResultName), &result)
	if writeErr == nil && (runErr == nil || !isRollbackFailure(runErr)) {
		_ = os.Remove(journal)
	}
	if writeErr != nil {
		return writeErr
	}
	return runErr
}

type rollbackFailure struct{ err error }

func (e rollbackFailure) Error() string { return e.err.Error() }
func (e rollbackFailure) Unwrap() error { return e.err }

func isRollbackFailure(err error) bool {
	var target rollbackFailure
	return errors.As(err, &target)
}

func applyTransaction(tx *updateTransaction) error {
	payload, err := os.ReadFile(tx.Payload)
	if err != nil {
		return fmt.Errorf("read staged executable: %w", err)
	}
	if sumBytes(payload) != tx.PayloadSum {
		return fmt.Errorf("staged executable no longer matches its verified hash")
	}
	if len(tx.Targets) == 0 {
		return fmt.Errorf("update transaction has no targets")
	}
	seen := make(map[string]bool)
	for _, target := range tx.Targets {
		base := filepath.Base(target)
		if base != "jms.exe" && base != "jumpserver.exe" || filepath.Dir(target) == "" {
			return fmt.Errorf("update transaction names an unsupported target")
		}
		key := strings.ToLower(target)
		if seen[key] {
			return fmt.Errorf("update transaction repeats a target")
		}
		seen[key] = true
	}
	backupDir := filepath.Join(filepath.Dir(tx.Payload), "backup")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return err
	}
	// Copy every old executable before changing any target. A later resume may
	// find some targets already replaced, but never loses the only old copy.
	for i, target := range tx.Targets {
		_, backupErr := os.Stat(filepath.Join(backupDir, strconv.Itoa(i)+".bak"))
		_, absentErr := os.Stat(filepath.Join(backupDir, strconv.Itoa(i)+".absent"))
		if backupErr == nil || absentErr == nil {
			continue
		}
		old, err := os.ReadFile(target)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.WriteFile(filepath.Join(backupDir, strconv.Itoa(i)+".absent"), []byte("absent\n"), 0o600); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("back up %s: %w", target, err)
		}
		if err := os.WriteFile(filepath.Join(backupDir, strconv.Itoa(i)+".bak"), old, 0o600); err != nil {
			return fmt.Errorf("back up %s: %w", target, err)
		}
	}
	replaceAll := func() error {
		for _, target := range tx.Targets {
			current, err := os.ReadFile(target)
			if err == nil && sumBytes(current) == tx.PayloadSum {
				continue
			}
			if err := replaceWindowsFile(target, payload); err != nil {
				return err
			}
			check, err := os.ReadFile(target)
			if err != nil || sumBytes(check) != tx.PayloadSum {
				return fmt.Errorf("verification after replacing %s failed", target)
			}
		}
		return nil
	}
	if err := replaceAll(); err != nil {
		if rbErr := rollbackWindows(tx, backupDir); rbErr != nil {
			return rollbackFailure{fmt.Errorf("%v; rollback also failed: %w", err, rbErr)}
		}
		return err
	}
	return nil
}

func replaceWindowsFile(target string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(target), ".jms-update-*")
	if err != nil {
		return fmt.Errorf("stage update beside %s: %w", target, err)
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, 0o755); err != nil {
		return err
	}
	if err := os.Rename(name, target); err != nil {
		return fmt.Errorf("replace %s: %w", target, err)
	}
	return nil
}

func rollbackWindows(tx *updateTransaction, backupDir string) error {
	var failures []string
	for i, target := range tx.Targets {
		backup, err := os.ReadFile(filepath.Join(backupDir, strconv.Itoa(i)+".bak"))
		if err == nil {
			if err := replaceWindowsFile(target, backup); err != nil {
				failures = append(failures, err.Error())
			}
			continue
		}
		if _, absentErr := os.Stat(filepath.Join(backupDir, strconv.Itoa(i)+".absent")); absentErr == nil {
			if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, err.Error())
			}
			continue
		}
		failures = append(failures, "backup missing for "+target)
	}
	if len(failures) > 0 {
		return fmt.Errorf("%s", strings.Join(failures, "; "))
	}
	return nil
}

func helperAlive(txDir string) bool {
	data, err := os.ReadFile(filepath.Join(txDir, "helper.pid"))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(handle)
	event, _ := windows.WaitForSingleObject(handle, 0)
	return event != windows.WAIT_OBJECT_0
}

func spawnResumeHelper(tx *updateTransaction, journal string) error {
	cmd := exec.Command(tx.Helper)
	cmd.Env = append(os.Environ(), helperEnv+"="+journal, "JMS_UPDATE_RESUME=1")
	cmd.Dir = filepath.Dir(tx.Payload)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("resume update helper: %w", err)
	}
	return cmd.Process.Release()
}

// WaitForPending blocks a new jms invocation until a previously scheduled
// update finishes. It never blocks when no update is in progress.
func WaitForPending() error {
	_, journal, err := updatePaths()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(60 * time.Second)
	spawned := false
	for {
		data, err := os.ReadFile(journal)
		if errors.Is(err, os.ErrNotExist) {
			// Transaction payloads are no longer needed after the journal is
			// removed. A still-running helper locks its own image, so RemoveAll
			// may leave that one file for a later invocation to clean up.
			matches, _ := filepath.Glob(filepath.Join(filepath.Dir(journal), "tx-*"))
			for _, dir := range matches {
				_ = os.RemoveAll(dir)
			}
			return nil
		}
		if err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("a jms update is still pending; close other jms processes and run jms again")
		}
		var tx updateTransaction
		if err := json.Unmarshal(data, &tx); err != nil {
			return fmt.Errorf("a jms update transaction is corrupt; remove %s after checking the installation", journal)
		}
		txDir := filepath.Dir(tx.Payload)
		info, statErr := os.Stat(journal)
		// A helper started by the updating process often has not written its
		// PID yet. Give it a short head start before considering a resume.
		if statErr == nil && time.Since(info.ModTime()) > 3*time.Second && !helperAlive(txDir) && !spawned {
			if err := spawnResumeHelper(&tx, journal); err != nil {
				return err
			}
			spawned = true
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// TakeNotification consumes the result written by the helper.
func TakeNotification() string {
	state, _, err := updatePaths()
	if err != nil {
		return ""
	}
	path := filepath.Join(state, updateResultName)
	var result updateResult
	if err := readJSON(path, &result); err != nil {
		return ""
	}
	_ = os.Remove(path)
	if result.OK {
		return fmt.Sprintf("jms update to %s completed.", result.Version)
	}
	return fmt.Sprintf("jms update to %s failed and the previous version was kept: %s", result.Version, result.Error)
}
