// Package secret keeps small files encrypted at rest: AES-256-GCM under a key held in the macOS login keychain
// (through security(1), never with the key on a command line), or in memory for tests. The comparison store
// (internal/gateway) uses it, under its own keychain item. Where there is no keychain (Linux) the store is not
// sealed at all: it is written with WriteFileAtomic, readable by its owner alone.
package secret

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Key is a 32-byte AES key kept somewhere safer than the file it protects.
type Key interface {
	// Get returns the key, making and storing one first when there is none and create is set. Without create, no key
	// is (nil, nil).
	Get(create bool) ([]byte, error)
	Name() string // for logs: "keychain odx/compare-key", "memory"
}

// Runner runs a command with stdin and returns its stdout, stderr and exit status; the tests replace it.
type Runner func(ctx context.Context, stdin string, name string, args ...string) (stdout, stderr []byte, exitCode int, err error)

// ExecRunner runs the command for real, in a session of its own (no controlling terminal), so that
// security(1)'s password prompt reads stdin rather than a terminal the gateway may have been started from. A
// non-zero exit is reported in exitCode with a nil error.
func ExecRunner(ctx context.Context, stdin string, name string, args ...string) ([]byte, []byte, int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.Bytes(), errb.Bytes(), ee.ExitCode(), nil
	}
	return out.Bytes(), errb.Bytes(), 0, err
}

// Keychain is a key held in the macOS login keychain as a generic password (Service, Account), 64 hex characters.
// It is created once, written through stdin (the value twice: the prompt asks to retype it), and read back with
// `find-generic-password -w` (stdout only) to confirm it was stored whole: security exits 0 even when the two
// entries differ. The Security framework itself would need cgo, which this repo does not use. The key is cached
// after the first read: security(1) takes tens of milliseconds per call.
type Keychain struct {
	Service, Account string
	Label            string // shown in Keychain Access
	Run              Runner // nil: ExecRunner

	mu  sync.Mutex
	key []byte
}

// errSecItemNotFound is security(1)'s exit status when no item matches.
const errSecItemNotFound = 44

func (k *Keychain) Name() string { return "keychain " + k.Service + "/" + k.Account }

func (k *Keychain) security(stdin string, args ...string) ([]byte, int, error) {
	run := k.Run
	if run == nil {
		run = ExecRunner
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, errb, code, err := run(ctx, stdin, "/usr/bin/security", args...)
	if err != nil {
		return nil, -1, fmt.Errorf("keychain: %s: %w", args[0], err)
	}
	if code != 0 && code != errSecItemNotFound {
		return nil, code, fmt.Errorf("keychain: %s exited %d: %s", args[0], code, Sanitize(errb))
	}
	return out, code, nil
}

// read returns the key stored under service, or nil when the keychain has none.
func (k *Keychain) read(service string) ([]byte, error) {
	out, code, err := k.security("", "find-generic-password", "-s", service, "-a", k.Account, "-w")
	if err != nil {
		return nil, err
	}
	if code == errSecItemNotFound {
		return nil, nil
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(out)))
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("keychain: the %s/%s key is not 32 bytes of hex", service, k.Account)
	}
	return key, nil
}

func (k *Keychain) Get(create bool) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.key != nil {
		return k.key, nil
	}
	key, err := k.read(k.Service)
	if err != nil {
		return nil, err
	}
	if key == nil && create {
		if key, err = k.create(); err != nil {
			return nil, err
		}
	}
	k.key = key
	return key, nil
}

func (k *Keychain) create() ([]byte, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := k.store(key); err != nil {
		return nil, err
	}
	return key, nil
}

// store writes key under Service and reads it back.
func (k *Keychain) store(key []byte) error {
	h := hex.EncodeToString(key)
	label := k.Label
	if label == "" {
		label = k.Service
	}
	if _, code, err := k.security(h+"\n"+h+"\n", "add-generic-password", "-U", "-s", k.Service, "-a", k.Account, "-l", label, "-w"); err != nil {
		return err
	} else if code != 0 {
		return fmt.Errorf("keychain: add-generic-password exited %d", code)
	}
	back, err := k.read(k.Service)
	if err != nil {
		return err
	}
	if !bytes.Equal(back, key) {
		return fmt.Errorf("keychain: the %s/%s key did not read back as written", k.Service, k.Account)
	}
	return nil
}

// Memory is a key held in memory only, made on first use: for tests. A file sealed with it cannot be opened by
// another process.
type Memory struct {
	mu  sync.Mutex
	key []byte
}

func (m *Memory) Get(create bool) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.key == nil && create {
		m.key = make([]byte, 32)
		if _, err := rand.Read(m.key); err != nil {
			m.key = nil
			return nil, err
		}
	}
	return m.key, nil
}

func (*Memory) Name() string { return "memory" }

var (
	// ErrNotSealed: the data does not start with the expected magic (another kind of file, or a plain one).
	ErrNotSealed = errors.New("not a sealed file of this kind")
	// ErrWrongKey: the data does not decrypt with the key (another key, or it was altered).
	ErrWrongKey = errors.New("does not decrypt with the key")
)

func gcm(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts plain with AES-256-GCM: magic, then a random nonce, then the ciphertext; the magic is
// authenticated with it.
func Seal(key []byte, magic string, plain []byte) ([]byte, error) {
	aead, err := gcm(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte(magic), nonce...)
	return aead.Seal(out, nonce, plain, []byte(magic)), nil
}

// Open reverses Seal.
func Open(key []byte, magic string, b []byte) ([]byte, error) {
	aead, err := gcm(key)
	if err != nil {
		return nil, err
	}
	n := len(magic) + aead.NonceSize()
	if len(b) < n || string(b[:len(magic)]) != magic {
		return nil, ErrNotSealed
	}
	plain, err := aead.Open(nil, b[len(magic):n], b[n:], []byte(magic))
	if err != nil {
		return nil, ErrWrongKey
	}
	return plain, nil
}

// WriteFileAtomic writes b to path through a 0600 temporary file beside it and a rename, so a crash never leaves a
// half-written file and the content is never readable by others, even for a moment.
func WriteFileAtomic(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // after a successful rename there is nothing left to remove
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

var longRun = regexp.MustCompile(`[A-Za-z0-9+/=_.\-]{24,}`)

// Sanitize is a command's or server's error output fit for a log: short, with anything token-like removed.
func Sanitize(b []byte) string {
	s := longRun.ReplaceAllString(string(b), "<redacted>")
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return strings.TrimSpace(s)
}
