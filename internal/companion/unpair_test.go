package companion

import (
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/synctest"
)

func testTV(t *testing.T, httpClient *http.Client, id string) *Client {
	t.Helper()
	c := NewClient(filepath.Join(t.TempDir(), "pair.json"), id, id)
	c.http = httpClient
	return c
}

func pairTV(t *testing.T, tv *Client, desktop *Server, host string) {
	t.Helper()
	code, _ := desktop.NewCode()
	if _, err := tv.Pair(t.Context(), host, 80, code); err != nil {
		t.Fatal(err)
	}
}

func TestServerRevokesEventStreams(t *testing.T) {
	for _, action := range []string{"forget", "replace key"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := NewServer(ServerConfig{}, Handlers{})
				httpClient := httptest.NewTestServer(t, s.routes()).Client()
				a, b := testTV(t, httpClient, "A"), testTV(t, httpClient, "B")
				pairTV(t, a, s, "desktop")
				pairTV(t, b, s, "desktop")
				otherA := NewClient(a.path, "A", "A") // another stream under A's key
				otherA.http = httpClient
				var gotA, gotB []Event
				go a.Run(t.Context(), func(ev Event) { gotA = append(gotA, ev) }, nil)
				go otherA.Run(t.Context(), nil, nil)
				go b.Run(t.Context(), func(ev Event) { gotB = append(gotB, ev) }, nil)
				synctest.Wait()
				if n := s.Online(); n != 2 {
					t.Fatalf("online before %s = %d, want 2", action, n)
				}
				if !a.Online() || !otherA.Online() {
					t.Fatal("both of A's streams must be connected")
				}

				if action == "forget" {
					if err := s.Forget("A"); err != nil {
						t.Fatal(err)
					}
				} else {
					pairTV(t, testTV(t, httpClient, "A"), s, "desktop")
				}
				if n := s.Online(); n != 1 {
					t.Fatalf("online after %s = %d, want 1", action, n)
				}
				if n := s.Handoff(Handoff{PositionSec: 42}); n != 1 {
					t.Fatalf("handoff sent to %d streams, want 1", n)
				}
				synctest.Wait()
				if a.Online() || otherA.Online() || len(gotA) != 0 {
					t.Fatalf("revoked A online = (%v, %v), events = %v", a.Online(), otherA.Online(), gotA)
				}
				if len(gotB) != 1 || gotB[0].Type != EvHandoff {
					t.Fatalf("B events = %v, want one handoff", gotB)
				}
			})
		})
	}
}

func TestKeyChangesDuringEventUpgrade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewServer(ServerConfig{}, Handlers{})
		httpClient := httptest.NewTestServer(t, s.routes()).Client()
		tv := testTV(t, httpClient, "A")
		pairTV(t, tv, s, "desktop")

		// Pause the upgrade after verify and replace the key before registration.
		upgrade := httptest.NewTestServer(t, s.routes())
		resume := make(chan struct{})
		var hijacked bool
		upgrade.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateHijacked {
				hijacked = true
				select {
				case <-resume:
				case <-t.Context().Done():
				}
			}
		}
		tv.http = upgrade.Client()
		go tv.Run(t.Context(), nil, nil)
		synctest.Wait()
		if !hijacked {
			t.Fatal("event stream never reached the upgrade")
		}
		pairTV(t, testTV(t, httpClient, "A"), s, "desktop")
		close(resume)
		synctest.Wait()
		if tv.Online() || s.Online() != 0 {
			t.Fatal("a stream verified with the previous key stayed online")
		}
	})
}

func TestUnpairClosesClientStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewServer(ServerConfig{}, Handlers{})
		tv := testTV(t, httptest.NewTestServer(t, s.routes()).Client(), "A")
		pairTV(t, tv, s, "desktop")
		var events []Event
		read := make(chan struct{})
		go tv.Run(t.Context(), func(ev Event) { events = append(events, ev) }, func(online bool) {
			if online {
				select {
				case <-read:
				case <-t.Context().Done():
				}
			}
		})
		synctest.Wait()
		// Leave a valid frame waiting while the client is still in onStatus.
		if !tv.Online() || s.Handoff(Handoff{PositionSec: 1}) != 1 {
			t.Fatal("TV did not connect")
		}
		synctest.Wait()
		if err := tv.Unpair(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if tv.Online() || s.Online() != 0 || s.Handoff(Handoff{PositionSec: 2}) != 0 {
			t.Fatal("unpaired TV still has an event stream")
		}
		close(read)
		synctest.Wait()
		if len(events) != 0 {
			t.Fatalf("unpaired TV received %v", events)
		}
	})
}

func TestUnpairRightAfterConnectEndsOffline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewServer(ServerConfig{}, Handlers{})
		tv := testTV(t, httptest.NewTestServer(t, s.routes()).Client(), "A")
		pairTV(t, tv, s, "desktop")
		var shown []bool
		go tv.Run(t.Context(), nil, func(online bool) {
			if online && len(shown) == 0 {
				// The TV unpairs and publishes offline before this stream's online lands.
				if err := tv.Unpair(); err != nil {
					t.Error(err)
				}
				shown = append(shown, false)
			}
			shown = append(shown, online)
		})
		synctest.Wait()
		if len(shown) == 0 || shown[len(shown)-1] || tv.Online() {
			t.Fatalf("statuses shown = %v, online = %v; want offline last", shown, tv.Online())
		}
	})
}

func TestClientReconnectsAfterPairAndRehost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := NewServer(ServerConfig{}, Handlers{})
		cfg := ServerConfig{StateDir: t.TempDir()}
		second := NewServer(cfg, Handlers{})
		mux := http.NewServeMux()
		mux.Handle("first.test/", first.routes())
		mux.Handle("second.test/", second.routes())
		tv := testTV(t, httptest.NewTestServer(t, mux).Client(), "A")
		go tv.Run(t.Context(), nil, nil)
		synctest.Wait()
		pairTV(t, tv, first, "first.test")
		synctest.Wait()
		if first.Online() != 1 {
			t.Fatal("TV did not connect to the first desktop")
		}
		pairTV(t, tv, second, "second.test")
		synctest.Wait()
		if first.Online() != 0 || second.Online() != 1 {
			t.Fatal("pair did not move the stream to the second desktop")
		}

		moved := NewServer(cfg, Handlers{}) // same desktop and key at another address
		mux.Handle("moved.test/", moved.routes())
		peer, _ := tv.Paired()
		peer.Host = "moved.test"
		tv.Rehost(peer)
		synctest.Wait()
		if second.Online() != 0 || moved.Online() != 1 {
			t.Fatal("rehost did not move the stream to the new address")
		}
	})
}
