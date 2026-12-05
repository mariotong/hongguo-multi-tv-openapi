package tvbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/ipv4"
)

const (
	avTransportService   = "urn:schemas-upnp-org:service:AVTransport:1"
	castListenWindow     = 3 * time.Second
	castDescribeLimit    = 1 << 20
	maxCastLocations     = 64
	maxCastDescribeConns = 8
)

// ssdpAddr is where M-SEARCH goes; tests point it at a loopback responder.
var ssdpAddr = &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}

var castSearchTargets = []string{
	"urn:schemas-upnp-org:device:MediaRenderer:1",
	avTransportService,
}

// castClient talks to LAN renderers directly: an environment proxy cannot
// reach a TV on the local network.
var castClient = &http.Client{
	Timeout: 8 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
	Transport: &http.Transport{
		DialContext:     (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
		IdleConnTimeout: 30 * time.Second,
	},
}

// DiscoverCastDevices scans the LAN via SSDP for UPnP MediaRenderer devices
// with an AVTransport service. It listens until ctx's deadline or for
// castListenWindow, whichever is sooner, and returns an empty slice when no
// renderer answers.
func DiscoverCastDevices(ctx context.Context) ([]CastDevice, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		return nil, fmt.Errorf("tvbox: SSDP listen: %w", err)
	}
	defer conn.Close()
	if err := sendMSearch(conn); err != nil {
		return nil, err
	}
	end := time.Now().Add(castListenWindow)
	if d, ok := ctx.Deadline(); ok && d.Before(end) {
		end = d
	}
	_ = conn.SetReadDeadline(end)
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
	defer stop()

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		devices []CastDevice
		seen    = map[string]bool{}
		sem     = make(chan struct{}, maxCastDescribeConns)
		buf     = make([]byte, 8<<10)
	)
	for {
		n, raddr, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		loc := ssdpLocation(buf[:n], raddr)
		if loc == "" || seen[loc] || len(seen) >= maxCastLocations {
			continue
		}
		seen[loc] = true
		wg.Add(1)
		go func(loc string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			if dev, err := describeCastDevice(ctx, loc); err == nil {
				mu.Lock()
				devices = append(devices, dev)
				mu.Unlock()
			}
		}(loc)
	}
	wg.Wait()
	return uniqueCastDevices(devices), nil
}

// sendMSearch sends one M-SEARCH per search target out of every multicast
// IPv4 interface, so a VPN or TUN default route does not swallow it.
func sendMSearch(conn *net.UDPConn) error {
	var ifaces []*net.Interface
	if ssdpAddr.IP.IsMulticast() {
		all, _ := net.Interfaces()
		for i := range all {
			ifi := &all[i]
			if ifi.Flags&net.FlagUp != 0 && ifi.Flags&net.FlagMulticast != 0 && ifi.Flags&net.FlagLoopback == 0 && hasIPv4(ifi) {
				ifaces = append(ifaces, ifi)
			}
		}
	}
	pc := ipv4.NewPacketConn(conn)
	_ = pc.SetMulticastTTL(2)
	var lastErr error
	sent := 0
	send := func() {
		for _, st := range castSearchTargets {
			msg := "M-SEARCH * HTTP/1.1\r\n" +
				"HOST: 239.255.255.250:1900\r\n" +
				"MAN: \"ssdp:discover\"\r\n" +
				"MX: 2\r\n" +
				"ST: " + st + "\r\n" +
				"USER-AGENT: MyTV/1.0 UPnP/1.1\r\n\r\n"
			if _, err := conn.WriteToUDP([]byte(msg), ssdpAddr); err != nil {
				lastErr = err
			} else {
				sent++
			}
		}
	}
	send() // default route
	for _, ifi := range ifaces {
		if pc.SetMulticastInterface(ifi) == nil {
			send()
		}
	}
	if sent == 0 {
		return fmt.Errorf("tvbox: SSDP M-SEARCH: %w", lastErr)
	}
	return nil
}

func hasIPv4(ifi *net.Interface) bool {
	addrs, _ := ifi.Addrs()
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil {
			return true
		}
	}
	return false
}

func castHostAllowed(host string, sender *net.UDPAddr) bool {
	ip, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	if sender != nil && sender.IP != nil {
		if sip, ok := netip.AddrFromSlice(sender.IP); ok && sip.Unmap() != ip {
			return false
		}
	}
	if ip.IsLoopback() {
		return ssdpAddr != nil && ssdpAddr.IP.IsLoopback()
	}
	return ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

// ssdpLocation returns the LOCATION of an SSDP search response if it is a
// same-host LAN http(s) URL matching sender, or "".
func ssdpLocation(packet []byte, sender *net.UDPAddr) string {
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(packet)), nil)
	if err != nil {
		return ""
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	loc := strings.TrimSpace(resp.Header.Get("Location"))
	u, err := url.Parse(loc)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !castHostAllowed(u.Hostname(), sender) {
		return ""
	}
	return loc
}

type upnpRoot struct {
	URLBase string     `xml:"URLBase"`
	Device  upnpDevice `xml:"device"`
}

type upnpDevice struct {
	FriendlyName string        `xml:"friendlyName"`
	UDN          string        `xml:"UDN"`
	Services     []upnpService `xml:"serviceList>service"`
	Devices      []upnpDevice  `xml:"deviceList>device"`
}

type upnpService struct {
	ServiceType string `xml:"serviceType"`
	ControlURL  string `xml:"controlURL"`
}

// avTransport finds the first AVTransport service in d or its embedded
// devices, with the device that offers it.
func (d *upnpDevice) avTransport() (*upnpDevice, *upnpService) {
	for i := range d.Services {
		if strings.HasPrefix(strings.TrimSpace(d.Services[i].ServiceType), "urn:schemas-upnp-org:service:AVTransport:") {
			return d, &d.Services[i]
		}
	}
	for i := range d.Devices {
		if dev, svc := d.Devices[i].avTransport(); svc != nil {
			return dev, svc
		}
	}
	return nil, nil
}

// describeCastDevice fetches the UPnP device description at location and
// returns its AVTransport renderer.
func describeCastDevice(ctx context.Context, location string) (CastDevice, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return CastDevice{}, err
	}
	resp, err := castClient.Do(req)
	if err != nil {
		return CastDevice{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return CastDevice{}, fmt.Errorf("tvbox: device description HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, castDescribeLimit))
	if err != nil {
		return CastDevice{}, err
	}
	return parseCastDescription(location, data)
}

func parseCastDescription(location string, data []byte) (CastDevice, error) {
	var root upnpRoot
	if err := xml.Unmarshal(data, &root); err != nil {
		return CastDevice{}, fmt.Errorf("tvbox: device description: %w", err)
	}
	dev, svc := root.Device.avTransport()
	if svc == nil || strings.TrimSpace(svc.ControlURL) == "" {
		return CastDevice{}, fmt.Errorf("tvbox: %s has no AVTransport service", location)
	}
	locURL, err := url.Parse(location)
	if err != nil {
		return CastDevice{}, err
	}
	base, err := url.Parse(firstNonEmpty(root.URLBase, location))
	if err != nil {
		return CastDevice{}, err
	}
	ref, err := url.Parse(strings.TrimSpace(svc.ControlURL))
	if err != nil {
		return CastDevice{}, err
	}
	control := base.ResolveReference(ref)
	if (control.Scheme != "http" && control.Scheme != "https") || !strings.EqualFold(control.Hostname(), locURL.Hostname()) {
		return CastDevice{}, fmt.Errorf("tvbox: cast control URL %q does not match device host %q", control.String(), locURL.Hostname())
	}
	return CastDevice{
		ID:          firstNonEmpty(dev.UDN, root.Device.UDN, location),
		Name:        firstNonEmpty(dev.FriendlyName, root.Device.FriendlyName, control.Hostname()),
		Location:    location,
		ControlURL:  control.String(),
		ServiceType: strings.TrimSpace(svc.ServiceType),
		Host:        control.Hostname(),
	}, nil
}

// uniqueCastDevices drops repeats of one device (it answers once per search
// target and per interface) and sorts by name.
func uniqueCastDevices(devices []CastDevice) []CastDevice {
	out := []CastDevice{}
	seen := map[string]bool{}
	for _, d := range devices {
		if !seen[d.ID] {
			seen[d.ID] = true
			out = append(out, d)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// CastPlay pushes mediaURL (with optional title) to dev via UPnP AVTransport
// SetAVTransportURI + Play.
func CastPlay(ctx context.Context, dev CastDevice, mediaURL, title string) error {
	if strings.TrimSpace(title) == "" {
		title = "MyTV"
	}
	err := soapCall(ctx, dev, "SetAVTransportURI",
		"<InstanceID>0</InstanceID>"+
			"<CurrentURI>"+xmlText(mediaURL)+"</CurrentURI>"+
			"<CurrentURIMetaData>"+xmlText(didlLite(mediaURL, title))+"</CurrentURIMetaData>")
	if err != nil {
		return err
	}
	return soapCall(ctx, dev, "Play", "<InstanceID>0</InstanceID><Speed>1</Speed>")
}

// CastStop sends UPnP AVTransport Stop to dev.
func CastStop(ctx context.Context, dev CastDevice) error {
	return soapCall(ctx, dev, "Stop", "<InstanceID>0</InstanceID>")
}

func didlLite(mediaURL, title string) string {
	return `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/">` +
		`<item id="0" parentID="-1" restricted="1">` +
		`<dc:title>` + xmlText(title) + `</dc:title>` +
		`<upnp:class>object.item.videoItem</upnp:class>` +
		`<res protocolInfo="http-get:*:` + castMIME(mediaURL) + `:*">` + xmlText(mediaURL) + `</res>` +
		`</item></DIDL-Lite>`
}

func castMIME(mediaURL string) string {
	ext := ""
	if u, err := url.Parse(mediaURL); err == nil {
		ext = strings.ToLower(path.Ext(u.Path))
	}
	switch ext {
	case ".m3u8":
		return "application/vnd.apple.mpegurl"
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".mkv":
		return "video/x-matroska"
	case ".ts":
		return "video/mp2t"
	}
	return "*"
}

func xmlText(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func soapCall(ctx context.Context, dev CastDevice, action, args string) error {
	if dev.ControlURL == "" {
		return fmt.Errorf("tvbox: cast device %q has no control URL", dev.Name)
	}
	service := firstNonEmpty(dev.ServiceType, avTransportService)
	body := `<?xml version="1.0" encoding="utf-8"?>` +
		`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">` +
		`<s:Body><u:` + action + ` xmlns:u="` + xmlText(service) + `">` + args + `</u:` + action + `></s:Body></s:Envelope>`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dev.ControlURL, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPACTION", `"`+service+"#"+action+`"`)
	resp, err := castClient.Do(req)
	if err != nil {
		return fmt.Errorf("tvbox: cast %s: %w", action, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	var fault struct {
		Code string `xml:"Body>Fault>detail>UPnPError>errorCode"`
		Desc string `xml:"Body>Fault>detail>UPnPError>errorDescription"`
	}
	if xml.Unmarshal(data, &fault) == nil && fault.Code != "" {
		return fmt.Errorf("tvbox: cast %s: UPnP error %s %s", action, fault.Code, strings.TrimSpace(fault.Desc))
	}
	return fmt.Errorf("tvbox: cast %s: HTTP %d", action, resp.StatusCode)
}
