package main

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// computerName is the name people know this computer by: macOS's Computer Name ("Alex's Mac mini") where there is
// one, else empty (the gateway then uses the host name).
func computerName() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/scutil", "--get", "ComputerName").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
