package imagecache

import (
	"io"
	"net/http"
	"os"
	"testing"
	"time"
)

func expiredBlobRequest(id string) *http.Request {
	r := blobRequest(id, "expired")
	// Preserve escaping and order when this URL has to reach the origin.
	r.URL.RawQuery = "sig=expired%2Bsignature&exp=1&data=opaque%2Fpayload"
	return r
}

func TestExpiredURLHitsRetainedImageBeforeAndAfterRestart(t *testing.T) {
	m, _, _ := newTestManager(t)
	calls := 0
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return imageResponse("retained image"), nil
	})}
	readResponse(t, rt, blobRequest("a.expired_url", "initial"))
	path := cachedFilePath(t, m.state.Load().store, "a.expired_url")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := readResponse(t, rt, expiredBlobRequest("a.expired_url")); got != "retained image" {
		t.Fatal(got)
	}
	if calls != 1 {
		t.Fatal("expired signature bypassed the valid local image")
	}
	m.Close()
	restarted := New(m.path, t.Logf, t.Logf)
	defer restarted.Close()
	rt.manager = restarted
	if got := readResponse(t, rt, expiredBlobRequest("a.expired_url")); got != "retained image" || calls != 1 {
		t.Fatalf("restart did not reuse expired URL's image: body=%q origin calls=%d", got, calls)
	}
	after, err := os.Stat(path)
	if err != nil || !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("expired-URL hits extended local retention time")
	}
	counters := restarted.stats.snapshot().Counters
	if counters.Hits != 1 || counters.BypassRequests != 0 || counters.UpstreamRequests != 0 {
		t.Fatalf("expired URL hit was counted incorrectly: %+v", counters)
	}
}

func TestExpiredURLMissPreservesOriginRejection(t *testing.T) {
	for _, kind := range []string{"missing", "local_ttl_expired"} {
		t.Run(kind, func(t *testing.T) {
			m, _, _ := newTestManager(t)
			const id = "a.origin_rejects"
			if kind == "local_ttl_expired" {
				storeImageAt(t, m.state.Load().store, id, "old image", time.Now().Add(-25*time.Hour))
			}
			request := expiredBlobRequest(id)
			originalURL := request.URL.String()
			calls := 0
			const body = `{"error":{"message":"signature expired"}}`
			rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != originalURL {
					t.Error("origin request changed the original signed URL")
				}
				resp := imageResponse(body)
				resp.StatusCode = http.StatusForbidden
				resp.Header.Set("Content-Type", "application/json")
				return resp, nil
			})}
			for range 2 {
				resp, err := rt.RoundTrip(expiredBlobRequest(id))
				if err != nil {
					t.Fatal(err)
				}
				got, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusForbidden || string(got) != body {
					t.Fatalf("origin rejection was changed: status=%d body=%q error=%v", resp.StatusCode, got, err)
				}
			}
			if calls != 2 {
				t.Fatal("origin rejection was cached or stale image was reused")
			}
			if resp, hit := m.state.Load().store.lookup(id, 24*time.Hour, 1<<20); hit {
				resp.Body.Close()
				t.Fatal("rejected request left a usable cache entry")
			}
			counters := m.stats.snapshot().Counters
			if counters.Misses != 2 || counters.BypassRequests != 0 || counters.UpstreamRequests != 2 || counters.CacheWrites != 0 {
				t.Fatalf("expired URL miss was counted incorrectly: %+v", counters)
			}
		})
	}
}

func TestExpiredURLCanCacheSuccessfulOriginResponse(t *testing.T) {
	m, _, _ := newTestManager(t)
	calls := 0
	request := expiredBlobRequest("a.origin_accepts")
	originalURL := request.URL.String()
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != originalURL {
			t.Error("origin request changed the original signed URL")
		}
		return imageResponse("origin accepted image"), nil
	})}
	for range 2 {
		if got := readResponse(t, rt, expiredBlobRequest("a.origin_accepts")); got != "origin accepted image" {
			t.Fatal(got)
		}
	}
	counters := m.stats.snapshot().Counters
	if calls != 1 || counters.CacheWrites != 1 || counters.Hits != 1 || counters.Misses != 1 {
		t.Fatalf("accepted origin response was not reusable: calls=%d counters=%+v", calls, counters)
	}
}

func TestMalformedSignedURLsStillBypassRetainedImage(t *testing.T) {
	m, _, _ := newTestManager(t)
	const id = "a.strict_fields"
	storeImageAt(t, m.state.Load().store, id, "retained image", time.Now())
	calls := 0
	rt := &cachingTransport{manager: m, upstream: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return imageResponse("origin bypass response"), nil
	})}
	for _, query := range []string{
		"sig=s&data=d",
		"sig=s&exp=invalid&data=d",
		"sig=s&exp=0&data=d",
		"sig=s&exp=-1&data=d",
		"exp=1&data=d",
		"sig=&exp=1&data=d",
		"sig=s&exp=1",
		"sig=s&exp=1&data=",
		"sig=s&exp=1&exp=2&data=d",
	} {
		request := expiredBlobRequest(id)
		request.URL.RawQuery = query
		before := calls
		if got := readResponse(t, rt, request); got != "origin bypass response" || calls != before+1 {
			t.Fatalf("malformed fields reused the cached image: %s", query)
		}
	}
	before := calls
	if got := readResponse(t, rt, expiredBlobRequest(id)); got != "retained image" || calls != before {
		t.Fatal("malformed requests replaced the original cache entry")
	}
}
