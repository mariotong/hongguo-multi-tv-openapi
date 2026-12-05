package netproxy

import "golang.org/x/sys/windows/registry"

func readSystemProxies() systemProxies {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return systemProxies{}
	}
	defer k.Close()
	if on, _, err := k.GetIntegerValue("ProxyEnable"); err != nil || on == 0 {
		return systemProxies{}
	}
	server, _, err := k.GetStringValue("ProxyServer")
	if err != nil {
		return systemProxies{}
	}
	return ParseWinServer(server)
}
