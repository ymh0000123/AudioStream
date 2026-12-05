package stream

import (
	"net"
	"net/url"
	"strconv"
	"strings"
)

func playerURLs(listen *net.TCPAddr, configured string) (local, lan string) {
	player := func(host string) string {
		return (&url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(listen.Port))}).String()
	}
	if !listen.IP.IsUnspecified() {
		host := listen.IP.String()
		if listen.Zone != "" {
			host += "%" + listen.Zone
		}
		local = player(host)
		if !listen.IP.IsLoopback() {
			lan = local
		}
		return
	}
	local = player("localhost")
	host, _, _ := net.SplitHostPort(configured)
	if listen.IP.To4() != nil {
		local = player("127.0.0.1")
	} else if strings.Contains(host, ":") {
		// An explicit IPv6 wildcard may be v6-only (including on Windows).
		return player("::1"), ""
	}
	if ip := localIP(); ip != "" {
		lan = player(ip)
	}
	return
}

// localIP 获取本机局域网 IPv4 地址，优先选择常见内网网段
func localIP() string {
	var fallback string
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP.To4() == nil {
				continue
			}
			ip := ipNet.IP.To4()
			// 优先 192.168.x.x
			if ip[0] == 192 && ip[1] == 168 {
				return ip.String()
			}
			// 其次 10.x.x.x
			if ip[0] == 10 {
				if fallback == "" {
					fallback = ip.String()
				}
			}
			// 再次 172.16-31.x.x
			if ip[0] == 172 && ip[1] >= 16 && ip[1] <= 31 {
				if fallback == "" {
					fallback = ip.String()
				}
			}
			// 其他地址作为兜底
			if fallback == "" {
				fallback = ip.String()
			}
		}
	}
	return fallback
}
