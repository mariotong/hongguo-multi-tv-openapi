package netproxy

import (
	"context"
	"os/exec"
	"time"
)

func readSystemProxies() systemProxies {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/scutil", "--proxy").Output()
	if err != nil {
		return systemProxies{}
	}
	return ParseScutil(string(out))
}
