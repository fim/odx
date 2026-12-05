package secret_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fim/odx/internal/secret"
	"github.com/fim/odx/internal/secret/secrettest"
)

func keychainKey(k *secrettest.Keychain) *secret.Keychain {
	return &secret.Keychain{Service: "odx-test", Account: "some-key", Label: "test key", Run: k.Run}
}

func TestKeychainKeyIsMadeOnceThroughStdinAndReadBack(t *testing.T) {
	k := secrettest.New()
	kc := keychainKey(k)
	if key, err := kc.Get(false); err != nil || key != nil {
		t.Fatalf("no key yet: %v %v", key, err)
	}
	key, err := kc.Get(true)
	if err != nil || len(key) != 32 {
		t.Fatalf("create: %d bytes, %v", len(key), err)
	}
	stored := k.Items["odx-test/some-key"]
	if len(stored) != 64 {
		t.Fatalf("stored %d characters, want 64 hex", len(stored))
	}
	for _, argv := range k.Argv {
		for _, a := range argv {
			if strings.Contains(a, stored) {
				t.Fatalf("the key is on the command line: %v", argv[:2])
			}
		}
	}
	if !slicesContain(k.Stdin, stored+"\n"+stored+"\n") {
		t.Error("the key is not given on stdin, twice")
	}
	again, err := kc.Get(true)
	if err != nil || !bytes.Equal(again, key) {
		t.Fatalf("second get: %v", err)
	}
	for _, argv := range k.Argv[3:] {
		if argv[1] == "add-generic-password" {
			t.Error("a second get made a new key")
		}
	}
	if kc.Name() == "" {
		t.Error("no name")
	}
}

func TestKeychainKeyRefusesWhatItCannotTrust(t *testing.T) {
	k := secrettest.New()
	k.Twist = strings.Repeat("ab", 32)
	if _, err := keychainKey(k).Get(true); err == nil || !strings.Contains(err.Error(), "read back") {
		t.Errorf("a key that does not read back: %v", err)
	}
	k = secrettest.New()
	k.Fail = 51
	if _, err := keychainKey(k).Get(true); err == nil || !strings.Contains(err.Error(), "51") {
		t.Errorf("keychain refusing: %v", err)
	}
	k = secrettest.New()
	k.Items["odx-test/some-key"] = "not hex"
	if _, err := keychainKey(k).Get(false); err == nil || !strings.Contains(err.Error(), "32 bytes") {
		t.Errorf("a bad key: %v", err)
	}
}

func TestMemoryKey(t *testing.T) {
	var m secret.Memory
	if key, err := m.Get(false); err != nil || key != nil {
		t.Fatalf("empty: %v %v", key, err)
	}
	a, err := m.Get(true)
	if err != nil || len(a) != 32 {
		t.Fatal(err)
	}
	b, _ := m.Get(false)
	if !bytes.Equal(a, b) {
		t.Fatal("the memory key changed")
	}
}

func TestSealAndOpen(t *testing.T) {
	var m secret.Memory
	key, _ := m.Get(true)
	plain := []byte(`{"secret":"the order is 2, 1"}`)
	sealed, err := secret.Seal(key, "odx-test-v1\n", plain)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("order")) || !bytes.HasPrefix(sealed, []byte("odx-test-v1\n")) {
		t.Fatal("sealed in clear, or without its magic")
	}
	got, err := secret.Open(key, "odx-test-v1\n", sealed)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("open: %v", err)
	}
	if _, err := secret.Open(key, "other-v1\n", sealed); !errors.Is(err, secret.ErrNotSealed) {
		t.Errorf("another magic: %v", err)
	}
	other := bytes.Repeat([]byte{1}, 32)
	if _, err := secret.Open(other, "odx-test-v1\n", sealed); !errors.Is(err, secret.ErrWrongKey) {
		t.Errorf("another key: %v", err)
	}
	sealed[len(sealed)-1] ^= 1
	if _, err := secret.Open(key, "odx-test-v1\n", sealed); !errors.Is(err, secret.ErrWrongKey) {
		t.Errorf("tampered: %v", err)
	}
}

func TestWriteFileAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "f.bin")
	if err := secret.WriteFileAtomic(path, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := secret.WriteFileAtomic(path, []byte("two")); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	st, _ := os.Stat(path)
	if string(b) != "two" || st.Mode().Perm() != 0o600 {
		t.Fatalf("%q %v", b, st.Mode().Perm())
	}
	ents, _ := os.ReadDir(filepath.Dir(path))
	if len(ents) != 1 {
		t.Fatalf("temporary files left: %v", ents)
	}
}

// With ODX_KEYCHAIN_TEST=1, the real security(1) and login keychain, under a throwaway service name that is
// removed afterwards.
func TestKeychainKeyWithTheRealKeychain(t *testing.T) {
	if os.Getenv("ODX_KEYCHAIN_TEST") != "1" {
		t.Skip("ODX_KEYCHAIN_TEST is not 1")
	}
	kc := &secret.Keychain{Service: "odx-secret-test", Account: "compare-key", Label: "odx test key (safe to delete)"}
	t.Cleanup(func() {
		_, _, _, _ = secret.ExecRunner(context.Background(), "", "/usr/bin/security", "delete-generic-password", "-s", kc.Service, "-a", kc.Account)
	})
	key, err := kc.Get(true)
	if err != nil || len(key) != 32 {
		t.Fatalf("create: %v", err)
	}
	back, err := (&secret.Keychain{Service: kc.Service, Account: kc.Account}).Get(false)
	if err != nil || !bytes.Equal(back, key) {
		t.Fatalf("read back: %v", err)
	}
}

func slicesContain(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}
