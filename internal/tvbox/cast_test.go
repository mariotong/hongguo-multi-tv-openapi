package tvbox

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const nestedRendererXML = `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <device>
    <deviceType>urn:schemas-upnp-org:device:Basic:1</deviceType>
    <friendlyName>Root Hub</friendlyName>
    <UDN>uuid:root</UDN>
    <deviceList><device>
      <deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>
      <friendlyName>客厅电视</friendlyName>
      <UDN>uuid:tv-1</UDN>
      <serviceList>
        <service><serviceType>urn:schemas-upnp-org:service:RenderingControl:1</serviceType><controlURL>/rc</controlURL></service>
        <service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><controlURL>AVTransport/control</controlURL></service>
      </serviceList>
    </device></deviceList>
  </device>
</root>`

func urlBaseRendererXML(base string) string {
	return `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><URLBase>` + base + `</URLBase><device>
<friendlyName>Bedroom Box</friendlyName><UDN>uuid:box-2</UDN><serviceList>
<service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><controlURL>/upnp/av</controlURL></service>
</serviceList></device></root>`
}

// fakeSSDP answers every M-SEARCH it receives with one response per location.
func fakeSSDP(t *testing.T, locations ...string) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	old := ssdpAddr
	ssdpAddr = conn.LocalAddr().(*net.UDPAddr)
	t.Cleanup(func() { ssdpAddr = old; conn.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if !strings.HasPrefix(string(buf[:n]), "M-SEARCH * HTTP/1.1\r\n") || !strings.Contains(string(buf[:n]), `MAN: "ssdp:discover"`) {
				continue
			}
			for _, loc := range locations {
				resp := "HTTP/1.1 200 OK\r\nCACHE-CONTROL: max-age=1800\r\nST: upnp:rootdevice\r\nLOCATION: " + loc + "\r\nUSN: x\r\n\r\n"
				_, _ = conn.WriteToUDP([]byte(resp), from)
			}
		}
	}()
}

func TestDiscoverCastDevices(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dev/desc.xml":
			fmt.Fprint(w, nestedRendererXML)
		case "/box.xml":
			fmt.Fprint(w, urlBaseRendererXML(srv.URL+"/base/"))
		case "/printer.xml":
			fmt.Fprint(w, `<root><device><friendlyName>Printer</friendlyName><UDN>uuid:p</UDN></device></root>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	fakeSSDP(t, srv.URL+"/dev/desc.xml", srv.URL+"/box.xml", srv.URL+"/printer.xml", srv.URL+"/gone.xml")

	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	devs, err := DiscoverCastDevices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(srv.URL, "http://")
	want := []CastDevice{
		{ID: "uuid:box-2", Name: "Bedroom Box", Location: srv.URL + "/box.xml", ControlURL: srv.URL + "/upnp/av", ServiceType: avTransportService, Host: "127.0.0.1"},
		{ID: "uuid:tv-1", Name: "客厅电视", Location: srv.URL + "/dev/desc.xml", ControlURL: srv.URL + "/dev/AVTransport/control", ServiceType: avTransportService, Host: "127.0.0.1"},
	}
	if fmt.Sprint(devs) != fmt.Sprint(want) {
		t.Fatalf("devices (server %s):\n got %+v\nwant %+v", host, devs, want)
	}
}

func TestDiscoverCastDevicesNoneAnswer(t *testing.T) {
	fakeSSDP(t) // receives searches, answers nothing
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	devs, err := DiscoverCastDevices(ctx)
	if err != nil || devs == nil || len(devs) != 0 {
		t.Fatalf("devices = %#v, %v; want empty slice, nil", devs, err)
	}
}

type soapRequest struct {
	action string
	args   map[string]string
}

// fakeRenderer records the AVTransport actions it receives.
func fakeRenderer(t *testing.T, fail bool) (*httptest.Server, func() []soapRequest) {
	var mu sync.Mutex
	var got []soapRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var env struct {
			Body struct {
				Action struct {
					XMLName xml.Name
					Args    []struct {
						XMLName xml.Name
						Value   string `xml:",chardata"`
					} `xml:",any"`
				} `xml:",any"`
			} `xml:"Body"`
		}
		if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "text/xml") || xml.Unmarshal(body, &env) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		action := env.Body.Action.XMLName.Local
		if r.Header.Get("SOAPACTION") != `"`+avTransportService+"#"+action+`"` || env.Body.Action.XMLName.Space != avTransportService {
			http.Error(w, "bad SOAPACTION "+r.Header.Get("SOAPACTION"), http.StatusBadRequest)
			return
		}
		req := soapRequest{action: action, args: map[string]string{}}
		for _, a := range env.Body.Action.Args {
			req.args[a.XMLName.Local] = a.Value
		}
		mu.Lock()
		got = append(got, req)
		mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><detail>`+
				`<UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>714</errorCode><errorDescription>Illegal MIME-type</errorDescription></UPnPError>`+
				`</detail></s:Fault></s:Body></s:Envelope>`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []soapRequest { mu.Lock(); defer mu.Unlock(); return append([]soapRequest(nil), got...) }
}

func TestCastPlayAndStop(t *testing.T) {
	t.Parallel()
	srv, requests := fakeRenderer(t, false)
	dev := CastDevice{Name: "TV", ControlURL: srv.URL + "/av", ServiceType: avTransportService}
	mediaURL := "http://192.168.1.5:8080/s/tok/stream.m3u8?a=1&b=<2>"
	title := `猫 & 狗 <第1集> "HD"`
	if err := CastPlay(context.Background(), dev, mediaURL, title); err != nil {
		t.Fatal(err)
	}
	got := requests()
	if len(got) != 2 || got[0].action != "SetAVTransportURI" || got[1].action != "Play" {
		t.Fatalf("actions = %+v", got)
	}
	set := got[0].args
	if set["InstanceID"] != "0" || set["CurrentURI"] != mediaURL {
		t.Fatalf("SetAVTransportURI args = %+v", set)
	}
	var didl struct {
		Item struct {
			Title string `xml:"title"`
			Class string `xml:"class"`
			Res   struct {
				ProtocolInfo string `xml:"protocolInfo,attr"`
				URL          string `xml:",chardata"`
			} `xml:"res"`
		} `xml:"item"`
	}
	if err := xml.Unmarshal([]byte(set["CurrentURIMetaData"]), &didl); err != nil {
		t.Fatalf("metadata is not XML: %v\n%s", err, set["CurrentURIMetaData"])
	}
	if didl.Item.Title != title || didl.Item.Res.URL != mediaURL || didl.Item.Class != "object.item.videoItem" ||
		didl.Item.Res.ProtocolInfo != "http-get:*:application/vnd.apple.mpegurl:*" {
		t.Fatalf("DIDL-Lite = %+v", didl.Item)
	}
	if play := got[1].args; play["InstanceID"] != "0" || play["Speed"] != "1" {
		t.Fatalf("Play args = %+v", play)
	}

	if err := CastStop(context.Background(), dev); err != nil {
		t.Fatal(err)
	}
	if got = requests(); len(got) != 3 || got[2].action != "Stop" || got[2].args["InstanceID"] != "0" {
		t.Fatalf("stop actions = %+v", got)
	}
}

func TestCastPlayReportsUPnPError(t *testing.T) {
	t.Parallel()
	srv, requests := fakeRenderer(t, true)
	dev := CastDevice{Name: "TV", ControlURL: srv.URL + "/av"} // no service type: AVTransport:1
	err := CastPlay(context.Background(), dev, "http://h/a.flv", "x")
	if err == nil || !strings.Contains(err.Error(), "714") || !strings.Contains(err.Error(), "Illegal MIME-type") {
		t.Fatalf("err = %v", err)
	}
	if got := requests(); len(got) != 1 {
		t.Fatalf("Play sent after a failed SetAVTransportURI: %+v", got)
	}
}

func TestDiscoverCastDevicesRejectsSpoofedHostAndBoundsFlood(t *testing.T) {
	var hits int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		fmt.Fprint(w, nestedRendererXML)
	}))
	defer srv.Close()

	// 1. Spoofed host / metadata IP from loopback sender is rejected with 0 HTTP hits.
	fakeSSDP(t, "http://169.254.169.254/latest/meta-data/", "http://192.168.1.99:8080/desc.xml")
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	devs, err := DiscoverCastDevices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) != 0 {
		t.Fatalf("expected 0 devices for spoofed hosts, got %+v", devs)
	}

	// 2. parseCastDescription rejects cross-host URLBase / controlURL.
	if _, err := parseCastDescription("http://192.168.1.10:8080/desc.xml", []byte(urlBaseRendererXML("http://127.0.0.1:9000/"))); err == nil {
		t.Fatal("parseCastDescription accepted cross-host URLBase")
	}

	// 3. Burst of >64 unique locations is strictly capped at maxCastLocations.
	locs := make([]string, maxCastLocations+40)
	for i := range locs {
		locs[i] = fmt.Sprintf("%s/dev/%d.xml", srv.URL, i)
	}
	fakeSSDP(t, locs...)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel2()
	if _, err := DiscoverCastDevices(ctx2); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotHits := hits
	mu.Unlock()
	if gotHits > maxCastLocations {
		t.Fatalf("describeCastDevice hit %d times, want <= %d", gotHits, maxCastLocations)
	}
}
