package companion

import (
	"context"
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

var mdnsGroup = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

const serviceDomain = ServiceType + ".local."

// responder answers discovery for a desktop: mDNS PTR queries for the
// service, and broadcast probes on DiscoveryPort.
type responder struct {
	peer  func() Peer // the desktop as found, with the address facing the asker set by the responder
	conns []net.PacketConn
	wg    sync.WaitGroup
}

func startResponder(peer func() Peer) *responder {
	r := &responder{peer: peer}
	if c, err := net.ListenMulticastUDP("udp4", nil, mdnsGroup); err == nil {
		r.conns = append(r.conns, c)
		r.wg.Add(1)
		go r.serveMDNS(c)
	}
	if c, err := net.ListenPacket("udp4", ":"+strconv.Itoa(DiscoveryPort)); err == nil {
		r.conns = append(r.conns, c)
		r.wg.Add(1)
		go r.serveProbe(c)
	}
	return r
}

func (r *responder) close() {
	for _, c := range r.conns {
		c.Close()
	}
	r.wg.Wait()
}

func (r *responder) serveProbe(c net.PacketConn) {
	defer r.wg.Done()
	buf := make([]byte, 512)
	for {
		n, from, err := c.ReadFrom(buf)
		if err != nil {
			return
		}
		if strings.TrimSpace(string(buf[:n])) != probeMessage {
			continue
		}
		p := r.peer()
		p.Host = localIPFacing(from)
		b, _ := json.Marshal(p)
		_, _ = c.WriteTo(b, from)
	}
}

func (r *responder) serveMDNS(c *net.UDPConn) {
	defer r.wg.Done()
	buf := make([]byte, 9000)
	for {
		n, from, err := c.ReadFromUDP(buf)
		if err != nil {
			return
		}
		var m dnsmessage.Message
		if m.Unpack(buf[:n]) != nil || m.Header.Response {
			continue
		}
		asked := false
		for _, q := range m.Questions {
			if strings.EqualFold(q.Name.String(), serviceDomain) && (q.Type == dnsmessage.TypePTR || q.Type == dnsmessage.TypeALL) {
				asked = true
			}
		}
		if !asked {
			continue
		}
		p := r.peer()
		p.Host = localIPFacing(from)
		resp, err := mdnsAnswer(m.Header.ID, p)
		if err != nil {
			continue
		}
		// A querier on another port than 5353 is a one-shot (legacy
		// unicast) query: it is answered to its own address, which needs
		// no multicast lock on the TV's side.
		to := mdnsGroup
		if from.Port != 5353 {
			to = from
		}
		_, _ = c.WriteToUDP(resp, to)
	}
}

// mdnsAnswer is the PTR, SRV, TXT and A records of p.
func mdnsAnswer(id uint16, p Peer) ([]byte, error) {
	label := strings.NewReplacer(".", "-", " ", "-").Replace(p.Name)
	if label == "" {
		label = "MyDouyin"
	}
	inst, err := dnsmessage.NewName(label + "." + serviceDomain)
	if err != nil {
		return nil, err
	}
	svc := dnsmessage.MustNewName(serviceDomain)
	host := dnsmessage.MustNewName("mydouyin-" + p.ID + ".local.")
	ip := net.ParseIP(p.Host).To4()
	if ip == nil {
		ip = net.IPv4zero.To4()
	}
	hdr := func(name dnsmessage.Name, t dnsmessage.Type) dnsmessage.ResourceHeader {
		return dnsmessage.ResourceHeader{Name: name, Type: t, Class: dnsmessage.ClassINET, TTL: 120}
	}
	msg := dnsmessage.Message{
		Header: dnsmessage.Header{ID: id, Response: true, Authoritative: true},
		Answers: []dnsmessage.Resource{
			{Header: hdr(svc, dnsmessage.TypePTR), Body: &dnsmessage.PTRResource{PTR: inst}},
		},
		Additionals: []dnsmessage.Resource{
			{Header: hdr(inst, dnsmessage.TypeSRV), Body: &dnsmessage.SRVResource{Port: uint16(p.Port), Target: host}},
			{Header: hdr(inst, dnsmessage.TypeTXT), Body: &dnsmessage.TXTResource{TXT: []string{"id=" + p.ID, "name=" + p.Name, "ver=" + p.Version}}},
			{Header: hdr(host, dnsmessage.TypeA), Body: &dnsmessage.AResource{A: [4]byte(ip)}},
		},
	}
	return msg.Pack()
}

// parseMDNS reads a peer from an mDNS answer, or ok false.
func parseMDNS(b []byte, from *net.UDPAddr) (Peer, bool) {
	var m dnsmessage.Message
	if m.Unpack(b) != nil || !m.Header.Response {
		return Peer{}, false
	}
	var p Peer
	for _, rr := range append(m.Answers, m.Additionals...) {
		switch body := rr.Body.(type) {
		case *dnsmessage.SRVResource:
			p.Port = int(body.Port)
		case *dnsmessage.TXTResource:
			for _, kv := range body.TXT {
				k, v, _ := strings.Cut(kv, "=")
				switch k {
				case "id":
					p.ID = v
				case "name":
					p.Name = v
				case "ver":
					p.Version = v
				}
			}
		case *dnsmessage.AResource:
			if ip := net.IP(body.A[:]); !ip.IsUnspecified() {
				p.Host = ip.String()
			}
		}
	}
	if p.Host == "" && from != nil {
		p.Host = from.IP.String()
	}
	return p, p.ID != "" && p.Port != 0
}

// Discover looks for desktops for wait: an mDNS query and a broadcast
// probe, both answered to this socket.
func Discover(ctx context.Context, wait time.Duration) ([]Peer, error) {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	defer c.Close()
	q := dnsmessage.Message{Questions: []dnsmessage.Question{{
		Name: dnsmessage.MustNewName(serviceDomain), Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET,
	}}}
	query, _ := q.Pack()
	send := func() {
		_, _ = c.WriteToUDP(query, mdnsGroup)
		for _, b := range broadcastAddrs() {
			_, _ = c.WriteToUDP([]byte(probeMessage), &net.UDPAddr{IP: b, Port: DiscoveryPort})
		}
	}
	send()
	deadline := time.Now().Add(wait)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	found := map[string]Peer{}
	buf := make([]byte, 9000)
	resent := false
	for time.Now().Before(deadline) && ctx.Err() == nil {
		_ = c.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		n, from, err := c.ReadFromUDP(buf)
		if err != nil {
			if !resent && time.Until(deadline) < wait/2 {
				send() // one more round for a lost packet
				resent = true
			}
			continue
		}
		var p Peer
		if json.Unmarshal(buf[:n], &p) == nil && p.ID != "" {
			if p.Host == "" {
				p.Host = from.IP.String()
			}
		} else if mp, ok := parseMDNS(buf[:n], from); ok {
			p = mp
		} else {
			continue
		}
		found[p.ID] = p
	}
	out := make([]Peer, 0, len(found))
	for _, p := range found {
		out = append(out, p)
	}
	return out, nil
}

// broadcastAddrs is the limited broadcast and each IPv4 interface's
// directed broadcast.
func broadcastAddrs() []net.IP {
	out := []net.IP{net.IPv4bcast}
	ifs, _ := net.Interfaces()
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil || n.IP.IsLoopback() {
				continue
			}
			ip, mask := n.IP.To4(), n.Mask
			if len(mask) == 16 {
				mask = mask[12:]
			}
			b := make(net.IP, 4)
			for i := range b {
				b[i] = ip[i] | ^mask[i]
			}
			out = append(out, b)
		}
	}
	return out
}

// localIPFacing is this machine's address on the route to from.
func localIPFacing(from net.Addr) string {
	ua, ok := from.(*net.UDPAddr)
	if !ok {
		return ""
	}
	c, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: ua.IP, Port: 9})
	if err != nil {
		return ""
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}
