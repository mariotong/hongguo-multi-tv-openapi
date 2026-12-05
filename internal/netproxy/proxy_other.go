//go:build !darwin && !windows

package netproxy

func readSystemProxies() systemProxies { return systemProxies{} }
