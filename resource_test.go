package httprc_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lestrrat-go/httprc/v3"
	"github.com/lestrrat-go/httprc/v3/tracesink"
	"github.com/stretchr/testify/require"
)

func TestResourceCreation(t *testing.T) {
	t.Parallel()

	t.Run("valid resource creation", func(t *testing.T) {
		t.Parallel()
		resource, err := httprc.NewResource[map[string]string](
			"https://example.com/test",
			httprc.JSONTransformer[map[string]string](),
		)
		require.NoError(t, err)
		require.NotNil(t, resource)
		require.Equal(t, "https://example.com/test", resource.URL())
		require.Equal(t, httprc.DefaultMinInterval, resource.MinInterval())
		require.Equal(t, httprc.DefaultMaxInterval, resource.MaxInterval())
	})

	t.Run("resource with custom intervals", func(t *testing.T) {
		t.Parallel()
		minInterval := 30 * time.Second
		maxInterval := 2 * time.Hour

		resource, err := httprc.NewResource[map[string]string](
			"https://example.com/test",
			httprc.JSONTransformer[map[string]string](),
			httprc.WithMinInterval(minInterval),
			httprc.WithMaxInterval(maxInterval),
		)
		require.NoError(t, err)
		require.Equal(t, minInterval, resource.MinInterval())
		require.Equal(t, maxInterval, resource.MaxInterval())
	})

	t.Run("resource with invalid URL", func(t *testing.T) {
		t.Parallel()
		// Test with malformed URLs
		invalidURLs := []string{
			"",
			"not-a-url",
			"ftp://unsupported-scheme.com",
			"://missing-scheme",
		}

		for _, invalidURL := range invalidURLs {
			_, err := httprc.NewResource[map[string]string](
				invalidURL,
				httprc.JSONTransformer[map[string]string](),
			)
			// Note: The actual behavior depends on implementation
			// This test documents the current behavior
			if invalidURL == "" {
				require.Error(t, err, "empty URL should cause error")
			}
		}
	})
}

func TestResourceTransformers(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"string": "test",
				"number": 42,
				"bool":   true,
			})
		case "/bytes":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write([]byte("binary data"))
		case "/text":
			w.Header().Set("Content-Type", "text/plain")
			w.Write([]byte("plain text"))
		case "/invalid-json":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte("invalid json {"))
		}
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	traceDst := io.Discard
	if testing.Verbose() {
		traceDst = io.Discard
	}
	cl := httprc.NewClient(
		httprc.WithTraceSink(tracesink.NewSlog(slog.New(slog.NewJSONHandler(traceDst, nil)))),
	)
	ctrl, err := cl.Start(ctx)
	require.NoError(t, err, "client start should succeed")
	t.Cleanup(func() { ctrl.Shutdown(time.Second) })

	t.Run("JSON transformer", func(t *testing.T) {
		t.Parallel()
		resource, err := httprc.NewResource[map[string]any](
			srv.URL+"/json",
			httprc.JSONTransformer[map[string]any](),
		)
		require.NoError(t, err, "JSON resource creation should succeed")

		require.NoError(t, ctrl.Add(ctx, resource), "adding JSON resource should succeed")

		var data map[string]any
		require.NoError(t, resource.Get(&data), "getting JSON data should succeed")
		require.Equal(t, "test", data["string"])
		require.InEpsilon(t, 42.0, data["number"], 1e-9) // JSON numbers are float64
		require.Equal(t, true, data["bool"])
	})

	t.Run("bytes transformer", func(t *testing.T) {
		t.Parallel()
		resource, err := httprc.NewResource[[]byte](
			srv.URL+"/bytes",
			httprc.BytesTransformer(),
		)
		require.NoError(t, err, "bytes resource creation should succeed")

		require.NoError(t, ctrl.Add(ctx, resource), "adding bytes resource should succeed")

		var data []byte
		require.NoError(t, resource.Get(&data), "getting bytes data should succeed")
		require.Equal(t, []byte("binary data"), data)
	})

	t.Run("custom transformer", func(t *testing.T) {
		t.Parallel()
		customTransformer := httprc.TransformFunc[string](func(_ context.Context, res *http.Response) (string, error) {
			defer res.Body.Close()
			buf := make([]byte, 1024)
			n, _ := res.Body.Read(buf)
			return strings.ToUpper(string(buf[:n])), nil
		})

		resource, err := httprc.NewResource[string](
			srv.URL+"/text",
			customTransformer,
		)
		require.NoError(t, err, "custom transformer resource creation should succeed")

		require.NoError(t, ctrl.Add(ctx, resource), "adding custom transformer resource should succeed")

		var data string
		require.NoError(t, resource.Get(&data), "getting custom transformed data should succeed")
		require.Equal(t, "PLAIN TEXT", data)
	})

	t.Run("transformer error handling", func(t *testing.T) {
		t.Parallel()
		// JSON transformer should fail on invalid JSON
		resource, err := httprc.NewResource[map[string]any](
			srv.URL+"/invalid-json",
			httprc.JSONTransformer[map[string]any](),
		)
		require.NoError(t, err, "invalid JSON resource creation should succeed")

		require.NoError(t, ctrl.Add(ctx, resource, httprc.WithWaitReady(false)), "should add resource without waiting for ready")

		// Ready should time out (and return the error) due to invalid JSON
		// (if the initial request fails, it should not block indefinitely)
		tctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		require.Error(t, resource.Ready(tctx), "should not block indefinitely on invalid JSON")
	})
}

func TestResourceErrorHandling(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cl := httprc.NewClient()
	ctrl, err := cl.Start(ctx)
	require.NoError(t, err, "error handling test client start should succeed")
	t.Cleanup(func() { ctrl.Shutdown(time.Second) })

	t.Run("HTTP error responses", func(t *testing.T) {
		t.Parallel()
		errorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/404":
				http.NotFound(w, r)
			case "/500":
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			case "/timeout":
				time.Sleep(100 * time.Millisecond) // Simulate slow response
				w.Write([]byte("slow response"))
			}
		}))
		defer errorSrv.Close()

		// Test 404 error
		resource404, err := httprc.NewResource[[]byte](
			errorSrv.URL+"/404",
			httprc.BytesTransformer(),
		)
		require.NoError(t, err, "404 resource creation should succeed")

		require.NoError(t, ctrl.Add(ctx, resource404, httprc.WithWaitReady(false)), "adding 404 resource should succeed")

		readyCtx404, cancel404 := context.WithTimeout(ctx, time.Second)
		defer cancel404()
		require.Error(t, resource404.Ready(readyCtx404), "404 resource should not become ready")

		// Test 500 error
		resource500, err := httprc.NewResource[[]byte](
			errorSrv.URL+"/500",
			httprc.BytesTransformer(),
		)
		require.NoError(t, err, "500 resource creation should succeed")

		require.NoError(t, ctrl.Add(ctx, resource500, httprc.WithWaitReady(false)), "adding 500 resource should succeed")

		readyCtx500, cancel500 := context.WithTimeout(ctx, time.Second)
		defer cancel500()
		require.Error(t, resource500.Ready(readyCtx500), "500 resource should not become ready")
	})

	t.Run("network error", func(t *testing.T) {
		// Use a non-existent server
		resource, err := httprc.NewResource[[]byte](
			"http://127.0.0.1:99999/nonexistent",
			httprc.BytesTransformer(),
		)
		require.NoError(t, err, "network error test resource creation should succeed")

		require.NoError(t, ctrl.Add(ctx, resource, httprc.WithWaitReady(false)), "adding network error test resource should succeed")

		// Ready should fail due to connection error
		readyCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		require.Error(t, resource.Ready(readyCtx), "network error resource should not become ready")
	})

	t.Run("network error backs off instead of tight-looping", func(t *testing.T) {
		minInterval := 2 * time.Second
		resource, err := httprc.NewResource[[]byte](
			"http://127.0.0.1:1/unreachable",
			httprc.BytesTransformer(),
			httprc.WithMinInterval(minInterval),
		)
		require.NoError(t, err)

		// Next starts at epoch (time.Unix(0, 0)) so the resource is fetched
		// immediately; capture the time before Add so we can tell once a
		// failed fetch has pushed Next forward.
		before := time.Now()
		require.NoError(t, ctrl.Add(ctx, resource, httprc.WithWaitReady(false)))

		// Wait for the first failed fetch to move Next off its initial epoch
		// value. Polling avoids racing the fetch against a fixed sleep.
		require.Eventually(t, func() bool {
			return resource.Next().After(before)
		}, 5*time.Second, 50*time.Millisecond,
			"after a connection failure, Next should be pushed into the future, not left at epoch")

		// The backoff should be on the order of MinInterval, which is what
		// prevents the tight retry loop.
		require.GreaterOrEqual(t, resource.Next().Sub(before), minInterval/2,
			"after a connection failure, Next should be backed off by ~MinInterval")
	})

	t.Run("context cancellation", func(t *testing.T) {
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(2 * time.Second) // Slow response
			w.Write([]byte("slow response"))
		}))
		defer slowSrv.Close()

		resource, err := httprc.NewResource[[]byte](
			slowSrv.URL,
			httprc.BytesTransformer(),
		)
		require.NoError(t, err, "context cancellation test resource creation should succeed")

		require.NoError(t, ctrl.Add(ctx, resource, httprc.WithWaitReady(false)), "adding context cancellation test resource should succeed")

		// Create a context with short timeout
		readyCtx, readyCancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer readyCancel()

		err = resource.Ready(readyCtx)
		require.Error(t, err)
		require.True(t, errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled))
	})
}

func TestResourceCacheHeaders(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var requestCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++

		switch r.URL.Path {
		case "/cache-control":
			w.Header().Set("Cache-Control", "max-age=1")
			json.NewEncoder(w).Encode(map[string]int{"count": requestCount})
		case "/expires":
			w.Header().Set("Expires", time.Now().Add(1*time.Second).Format(http.TimeFormat))
			json.NewEncoder(w).Encode(map[string]int{"count": requestCount})
		case "/no-cache":
			w.Header().Set("Cache-Control", "no-cache")
			json.NewEncoder(w).Encode(map[string]int{"count": requestCount})
		default:
			json.NewEncoder(w).Encode(map[string]int{"count": requestCount})
		}
	}))
	t.Cleanup(srv.Close)

	cl := httprc.NewClient()
	ctrl, err := cl.Start(ctx)
	require.NoError(t, err, "cache headers test client start should succeed")
	t.Cleanup(func() { ctrl.Shutdown(time.Second) })

	t.Run("respect cache-control max-age", func(t *testing.T) {
		t.Parallel()
		resource, err := httprc.NewResource[map[string]int](
			srv.URL+"/cache-control",
			httprc.JSONTransformer[map[string]int](),
		)
		require.NoError(t, err, "cache control resource creation should succeed")

		// Set very short intervals to test cache behavior
		resource.SetMinInterval(100 * time.Millisecond)
		resource.SetMaxInterval(10 * time.Second)

		require.NoError(t, ctrl.Add(ctx, resource), "adding cache control resource should succeed")

		// Wait for cache to expire and resource to refresh
		time.Sleep(5 * time.Second)

		var data map[string]int
		require.NoError(t, resource.Get(&data), "getting cache control data should succeed")
		require.Greater(t, data["count"], 1, "resource should have been refreshed due to cache expiry")
	})
}

func TestResourceReady(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"status": "ready"})
	}))
	t.Cleanup(srv.Close)

	cl := httprc.NewClient()
	ctrl, err := cl.Start(ctx)
	require.NoError(t, err, "ready test client start should succeed")
	t.Cleanup(func() { ctrl.Shutdown(time.Second) })

	t.Run("resource becomes ready", func(t *testing.T) {
		t.Parallel()
		resource, err := httprc.NewResource[map[string]string](
			srv.URL+"/ready-test",
			httprc.JSONTransformer[map[string]string](),
		)
		require.NoError(t, err, "ready test resource creation should succeed")

		// Add without waiting for ready
		require.NoError(t, ctrl.Add(ctx, resource, httprc.WithWaitReady(false)), "adding ready test resource should succeed")

		// Now wait for it to become ready
		require.NoError(t, resource.Ready(ctx), "resource should become ready")

		var data map[string]string
		require.NoError(t, resource.Get(&data), "getting ready test data should succeed")
		require.Equal(t, "ready", data["status"])
	})

	t.Run("ready with timeout", func(t *testing.T) {
		t.Parallel()
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(2 * time.Second)
			json.NewEncoder(w).Encode(map[string]string{"status": "slow"})
		}))
		defer slowSrv.Close()

		resource, err := httprc.NewResource[map[string]string](
			slowSrv.URL,
			httprc.JSONTransformer[map[string]string](),
		)
		require.NoError(t, err, "ready timeout test resource creation should succeed")

		require.NoError(t, ctrl.Add(ctx, resource, httprc.WithWaitReady(false)), "adding ready timeout test resource should succeed")

		// Ready should timeout
		readyCtx, readyCancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer readyCancel()

		err = resource.Ready(readyCtx)
		require.Error(t, err)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestResourceIntervals(t *testing.T) {
	t.Parallel()

	t.Run("set and get intervals", func(t *testing.T) {
		t.Parallel()
		resource, err := httprc.NewResource[[]byte](
			"https://example.com/test",
			httprc.BytesTransformer(),
		)
		require.NoError(t, err, "intervals test resource creation should succeed")

		// Test default values
		require.Equal(t, httprc.DefaultMinInterval, resource.MinInterval())
		require.Equal(t, httprc.DefaultMaxInterval, resource.MaxInterval())

		// Set new values
		newMin := 5 * time.Minute
		newMax := 2 * time.Hour
		resource.SetMinInterval(newMin)
		resource.SetMaxInterval(newMax)

		require.Equal(t, newMin, resource.MinInterval())
		require.Equal(t, newMax, resource.MaxInterval())
	})

	t.Run("busy state", func(t *testing.T) {
		t.Parallel()
		resource, err := httprc.NewResource[[]byte](
			"https://example.com/test",
			httprc.BytesTransformer(),
		)
		require.NoError(t, err, "busy state test resource creation should succeed")

		// Initially not busy
		require.False(t, resource.IsBusy())

		// Set busy
		resource.SetBusy(true)
		require.True(t, resource.IsBusy())

		// Unset busy
		resource.SetBusy(false)
		require.False(t, resource.IsBusy())
	})
}

func TestResourceInterfaceType(t *testing.T) {
	t.Parallel()

	testcases := []struct {
		name   string
		bodies []string
		want   []any
	}{
		{
			name:   "null response",
			bodies: []string{`null`, `{"a":"b"}`, `null`},
			want:   []any{nil, map[string]any{"a": "b"}, nil},
		},
		{
			name:   "concrete type changes",
			bodies: []string{`{}`, `[]`, `"s"`},
			want:   []any{map[string]any{}, []any{}, "s"},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var body atomic.Value
			body.Store(tc.bodies[0])
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, body.Load().(string))
			}))
			t.Cleanup(srv.Close)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			t.Cleanup(cancel)

			ctrl, err := httprc.NewClient().Start(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { ctrl.Shutdown(time.Second) })

			resource, err := httprc.NewResource[any](srv.URL, httprc.JSONTransformer[any]())
			require.NoError(t, err)

			// Add and Refresh both run Sync on a worker goroutine.
			require.NoError(t, ctrl.Add(ctx, resource))
			require.Equal(t, tc.want[0], resource.Resource())

			for i := 1; i < len(tc.bodies); i++ {
				body.Store(tc.bodies[i])
				require.NoError(t, ctrl.Refresh(ctx, srv.URL))
				require.Equal(t, tc.want[i], resource.Resource())
			}
		})
	}
}

type httpClientFunc func(*http.Request) (*http.Response, error)

func (f httpClientFunc) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

// cancelOnClose is an empty response body that cancels a context when closed.
type cancelOnClose struct {
	cancel context.CancelFunc
}

func (cancelOnClose) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (c cancelOnClose) Close() error {
	c.cancel()
	return nil
}

var errCause = errors.New("caller gave up")

func TestResourceReadyOrErr(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cl := httprc.NewClient()
	ctrl, err := cl.Start(ctx)
	require.NoError(t, err, "client start should succeed")
	t.Cleanup(func() { ctrl.Shutdown(time.Second) })

	// newResource registers a resource without waiting for the first fetch.
	newResource := func(t *testing.T, u string, tr httprc.Transformer[[]byte]) *httprc.ResourceBase[[]byte] {
		t.Helper()
		resource, err := httprc.NewResource[[]byte](u, tr)
		require.NoError(t, err)
		require.NoError(t, ctrl.Add(ctx, resource, httprc.WithWaitReady(false)))
		return resource
	}
	// readyOrErr runs ReadyOrErr with a generous bound, and fails the test if
	// it only returned because that bound expired: the point of ReadyOrErr is
	// to return on its own once an attempt has failed.
	readyOrErr := func(t *testing.T, resource *httprc.ResourceBase[[]byte]) error {
		t.Helper()
		tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err := resource.ReadyOrErr(tctx)
		require.NotErrorIs(t, err, context.DeadlineExceeded, "ReadyOrErr waited for the context instead of reporting the failure")
		return err
	}

	t.Run("returns nil once the resource is ready", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(srv.Close)

		resource := newResource(t, srv.URL, httprc.BytesTransformer())
		require.NoError(t, readyOrErr(t, resource))
		require.NoError(t, resource.Ready(ctx))
		// And it keeps returning nil.
		require.NoError(t, readyOrErr(t, resource))
	})

	t.Run("returns the error of a failed first attempt", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "down", http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		resource := newResource(t, srv.URL, httprc.BytesTransformer())
		err := readyOrErr(t, resource)
		require.ErrorContains(t, err, "500")

		// The failure is remembered: later calls answer right away, too.
		require.ErrorContains(t, readyOrErr(t, resource), "500")
	})

	t.Run("returns the error of a transport failure", func(t *testing.T) {
		t.Parallel()
		resource := newResource(t, "http://127.0.0.1:1/unreachable", httprc.BytesTransformer())
		require.Error(t, readyOrErr(t, resource))
	})

	t.Run("returns the error of a transformer failure", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("not json"))
		}))
		t.Cleanup(srv.Close)

		resource, err := httprc.NewResource[map[string]any](srv.URL, httprc.JSONTransformer[map[string]any]())
		require.NoError(t, err)
		require.NoError(t, ctrl.Add(ctx, resource, httprc.WithWaitReady(false)))

		tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err = resource.ReadyOrErr(tctx)
		require.Error(t, err)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("waits while the first attempt is in flight", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
				_, _ = w.Write([]byte("ok"))
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})

		resource := newResource(t, srv.URL, httprc.BytesTransformer())

		// While the fetch hangs, ReadyOrErr is bounded by the context only.
		tctx, cancelShort := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancelShort()
		require.ErrorIs(t, resource.ReadyOrErr(tctx), context.DeadlineExceeded)

		// Once the fetch completes, it reports success.
		close(release)
		require.NoError(t, readyOrErr(t, resource))
	})

	t.Run("a failed refresh does not take readiness away", func(t *testing.T) {
		t.Parallel()
		var failing atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if failing.Load() {
				http.Error(w, "down", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(srv.Close)

		resource := newResource(t, srv.URL, httprc.BytesTransformer())
		require.NoError(t, readyOrErr(t, resource))

		failing.Store(true)
		require.Error(t, ctrl.Refresh(ctx, srv.URL), "the refresh itself must fail")

		// Both channels inside ReadyOrErr are closed now; it must keep
		// reporting the resource as ready, every time.
		for range 100 {
			require.NoError(t, resource.ReadyOrErr(ctx))
		}
		require.Equal(t, []byte("ok"), resource.Resource())
	})

	t.Run("a success after a failure makes it ready", func(t *testing.T) {
		t.Parallel()
		var failing atomic.Bool
		failing.Store(true)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if failing.Load() {
				http.Error(w, "down", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(srv.Close)

		resource := newResource(t, srv.URL, httprc.BytesTransformer())
		require.ErrorContains(t, readyOrErr(t, resource), "500")

		failing.Store(false)
		require.NoError(t, ctrl.Refresh(ctx, srv.URL))

		// The earlier failure is still recorded and ready is closed now; the
		// select inside ReadyOrErr may see either, so repeat.
		for range 100 {
			require.NoError(t, resource.ReadyOrErr(ctx))
		}
	})

	t.Run("reports the latest error while never ready", func(t *testing.T) {
		t.Parallel()
		var status atomic.Int32
		status.Store(http.StatusInternalServerError)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "down", int(status.Load()))
		}))
		t.Cleanup(srv.Close)

		resource := newResource(t, srv.URL, httprc.BytesTransformer())
		require.ErrorContains(t, readyOrErr(t, resource), "500")

		status.Store(http.StatusServiceUnavailable)
		require.Error(t, ctrl.Refresh(ctx, srv.URL))
		require.ErrorContains(t, readyOrErr(t, resource), "503")
	})

	t.Run("overlapping Syncs record their outcome once", func(t *testing.T) {
		t.Parallel()
		// Sync is exported and also runs from Controller.Refresh, so several
		// can overlap; none of them may close the attempt channel twice.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "down", http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		resource, err := httprc.NewResource[[]byte](srv.URL, httprc.BytesTransformer())
		require.NoError(t, err)

		const syncs = 20
		var wg sync.WaitGroup
		errs := make([]error, syncs)
		for i := range syncs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = resource.Sync(ctx)
			}()
		}
		wg.Wait()
		for i, err := range errs {
			require.Errorf(t, err, "sync %d should report the failed fetch", i)
		}
		require.ErrorContains(t, readyOrErr(t, resource), "500")
	})

	t.Run("a canceled Sync is not recorded as a failure", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(srv.Close)

		resource, err := httprc.NewResource[[]byte](srv.URL, httprc.BytesTransformer())
		require.NoError(t, err)

		canceled, cancelSync := context.WithCancel(ctx)
		cancelSync()
		require.ErrorIs(t, resource.Sync(canceled), context.Canceled)

		// Nothing has been recorded, so ReadyOrErr still waits.
		tctx, cancelShort := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancelShort()
		require.ErrorIs(t, resource.ReadyOrErr(tctx), context.DeadlineExceeded)

		require.NoError(t, resource.Sync(ctx))
		require.NoError(t, resource.ReadyOrErr(ctx))
	})

	t.Run("a Sync ended by its context is not recorded as a failure", func(t *testing.T) {
		t.Parallel()
		testcases := []struct {
			name    string
			context func() (context.Context, context.CancelFunc)
			want    error
		}{
			{
				name:    "deadline",
				context: func() (context.Context, context.CancelFunc) { return context.WithDeadline(ctx, time.Unix(0, 0)) },
				want:    context.DeadlineExceeded,
			},
			{
				name: "deadline with cause",
				context: func() (context.Context, context.CancelFunc) {
					return context.WithDeadlineCause(ctx, time.Unix(0, 0), errCause)
				},
				want: errCause,
			},
			{
				name: "cancel with cause",
				context: func() (context.Context, context.CancelFunc) {
					cctx, cancel := context.WithCancelCause(ctx)
					cancel(errCause)
					return cctx, func() {}
				},
				want: errCause,
			},
		}
		for _, tc := range testcases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte("ok"))
				}))
				t.Cleanup(srv.Close)

				resource, err := httprc.NewResource[[]byte](srv.URL, httprc.BytesTransformer())
				require.NoError(t, err)

				ended, cancelEnded := tc.context()
				defer cancelEnded()
				require.ErrorIs(t, resource.Sync(ended), tc.want)

				// Nothing has been recorded, so ReadyOrErr still waits.
				tctx, cancelShort := context.WithTimeout(ctx, 200*time.Millisecond)
				defer cancelShort()
				require.Equal(t, context.DeadlineExceeded, resource.ReadyOrErr(tctx))
			})
		}
	})

	t.Run("an endpoint failure is recorded even if the context ends afterwards", func(t *testing.T) {
		t.Parallel()
		sctx, cancelSync := context.WithCancel(ctx)
		defer cancelSync()

		// The context ends while doSync closes the body, after it has already
		// decided that the fetch failed with a 503.
		client := httpClientFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{},
				Body:       cancelOnClose{cancel: cancelSync},
			}, nil
		})
		resource, err := httprc.NewResource[[]byte]("http://example.invalid/", httprc.BytesTransformer(), httprc.WithHTTPClient(client))
		require.NoError(t, err)

		require.ErrorContains(t, resource.Sync(sctx), "503")
		require.ErrorIs(t, sctx.Err(), context.Canceled)
		require.ErrorContains(t, readyOrErr(t, resource), "503")
	})

	t.Run("wakes every concurrent waiter", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(100 * time.Millisecond)
			http.Error(w, "down", http.StatusBadGateway)
		}))
		t.Cleanup(srv.Close)

		resource := newResource(t, srv.URL, httprc.BytesTransformer())
		const waiters = 20
		errs := make(chan error, waiters)
		for range waiters {
			go func() { errs <- resource.ReadyOrErr(ctx) }()
		}
		for range waiters {
			select {
			case err := <-errs:
				require.ErrorContains(t, err, "502")
			case <-time.After(10 * time.Second):
				t.Fatal("a waiter was not woken by the failed attempt")
			}
		}
	})
}
