package bili

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

func TestFailedBuvidFetchNotRepeatedPerRequest(t *testing.T) {
	var spiCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/x/frontend/finger/spi" {
			spiCalls.Add(1)
			http.Error(w, "blocked", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	}))
	defer srv.Close()

	c := New(Config{BaseURL: srv.URL, Direct: true})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := c.getAPI(context.Background(), "/x/any", nil, false, ""); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := spiCalls.Load(); n != 1 {
		t.Fatalf("buvid fetched %d times after it failed, want 1", n)
	}
}
