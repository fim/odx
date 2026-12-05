// Package secrettest fakes security(1) for tests of keys kept in the macOS keychain.
package secrettest

import (
	"context"
	"strings"
	"sync"
)

// Keychain plays security(1) for find-generic-password -w and add-generic-password -w (value on stdin, typed
// twice, the first 128 characters kept, as the real tool does), recording every command line. Its Run method is a
// secret.Runner.
type Keychain struct {
	mu    sync.Mutex
	Items map[string]string // "service/account" → value
	Argv  [][]string
	Stdin []string
	Fail  int    // exit status for every call when not 0
	Twist string // stored instead of what was written, to fake a bad read-back
}

// New is an empty fake keychain.
func New() *Keychain { return &Keychain{Items: map[string]string{}} }

// Calls is how many times security(1) was run.
func (k *Keychain) Calls() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.Argv)
}

func (k *Keychain) Run(_ context.Context, stdin, name string, args ...string) ([]byte, []byte, int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.Argv = append(k.Argv, append([]string{name}, args...))
	k.Stdin = append(k.Stdin, stdin)
	if k.Fail != 0 {
		return nil, []byte("security: SecKeychainItemCreateFromContent (<default>): User interaction is not allowed."), k.Fail, nil
	}
	flag := func(f string) string {
		for i, a := range args {
			if a == f && i+1 < len(args) {
				return args[i+1]
			}
		}
		return ""
	}
	id := flag("-s") + "/" + flag("-a")
	switch args[0] {
	case "find-generic-password":
		v, ok := k.Items[id]
		if !ok {
			return nil, []byte("security: SecKeychainSearchCopyNext: The specified item could not be found in the keychain."), 44, nil
		}
		return []byte(v + "\n"), nil, 0, nil
	case "add-generic-password":
		if args[len(args)-1] != "-w" {
			return nil, []byte("value not read from stdin"), 2, nil
		}
		v, _, _ := strings.Cut(stdin, "\n")
		if len(v) > 128 {
			v = v[:128]
		}
		if k.Twist != "" {
			v = k.Twist
		}
		k.Items[id] = v
		return nil, nil, 0, nil
	}
	return nil, []byte("unexpected"), 2, nil
}
