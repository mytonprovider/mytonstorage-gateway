package httpServer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gofiber/fiber/v2"

	"mytonstorage-gateway/pkg/models"
	v1 "mytonstorage-gateway/pkg/models/api/v1"
	"mytonstorage-gateway/pkg/models/private"
	htmlTemplates "mytonstorage-gateway/pkg/templates"
)

type fakeFiles struct {
	bagIDs []string
}

func (f *fakeFiles) GetPathInfo(_ context.Context, bagID, _ string) (private.FolderInfo, error) {
	f.bagIDs = append(f.bagIDs, bagID)
	return private.FolderInfo{}, models.NewAppError(models.NotFoundErrorCode, "bag not found")
}

type fakeReports struct {
	reports
	statuses []v1.BanStatus
}

func (r *fakeReports) UpdateBanStatus(_ context.Context, statuses []v1.BanStatus) error {
	r.statuses = append(r.statuses, statuses...)
	return nil
}

func TestBagIDOutlivesRequest(t *testing.T) {
	cases := []struct {
		name   string
		suffix string
	}{
		{name: "bag", suffix: ""},
		{name: "path", suffix: "/index.html"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bagA := strings.Repeat("a", 64)
			bagB := strings.Repeat("b", 64)

			files := &fakeFiles{}
			app := fiber.New()
			h := New(app, files, nil, nil, nil, "", "", slog.New(slog.DiscardHandler))
			app.Get("/api/v1/gateway/:bagid", h.getBag)
			app.Get("/api/v1/gateway/:bagid/*", h.getPath)

			for _, bag := range []string{bagA, bagB} {
				req := httptest.NewRequest(fiber.MethodGet, "/api/v1/gateway/"+bag+tc.suffix, nil)
				resp, err := app.Test(req)
				if err != nil {
					t.Fatalf("app.Test: %v", err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}

			if len(files.bagIDs) != 2 {
				t.Fatalf("GetPathInfo calls = %d, want 2", len(files.bagIDs))
			}
			if files.bagIDs[0] != bagA {
				t.Fatalf("bag id of the first request = %s, want %s", files.bagIDs[0], bagA)
			}
		})
	}
}

func TestUpdateBanStatusChecksBagID(t *testing.T) {
	cases := []struct {
		name  string
		bagID string
		code  int
		want  string
	}{
		{name: "upper case hex", bagID: strings.Repeat("AB", 32), code: fiber.StatusOK, want: strings.Repeat("ab", 32)},
		{name: "not hex", bagID: strings.Repeat("o", 64), code: fiber.StatusBadRequest},
		{name: "short", bagID: strings.Repeat("ab", 31), code: fiber.StatusBadRequest},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reports := &fakeReports{}
			app := fiber.New()
			h := New(app, nil, reports, nil, nil, "", "", slog.New(slog.DiscardHandler))
			app.Put("/api/v1/bans", h.updateBanStatus)

			body := `[{"bag_id":"` + tc.bagID + `","status":true}]`
			req := httptest.NewRequest(fiber.MethodPut, "/api/v1/bans", strings.NewReader(body))
			resp, err := app.Test(req)
			if err != nil {
				t.Fatalf("app.Test: %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()

			if resp.StatusCode != tc.code {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.code)
			}
			if tc.want == "" {
				if len(reports.statuses) != 0 {
					t.Fatalf("UpdateBanStatus got %d statuses, want 0", len(reports.statuses))
				}
				return
			}
			if len(reports.statuses) != 1 || reports.statuses[0].BagID != tc.want {
				t.Fatalf("UpdateBanStatus got %+v, want bag id %s", reports.statuses, tc.want)
			}
		})
	}
}

type closeCounter struct {
	io.Reader
	closed atomic.Int32
}

func (c *closeCounter) Close() error {
	c.closed.Add(1)
	return nil
}

// listen serves app on a real connection: app.Test reads the body from memory and hides how the connection ends.
func listen(t *testing.T, app *fiber.App) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = app.Listener(ln) }()
	t.Cleanup(func() { _ = app.Shutdown() })
	return ln.Addr().String()
}

func serveStream(app *fiber.App, src io.ReadCloser, size int) {
	app.Get("/", func(c *fiber.Ctx) error {
		return (&handler{}).serveFile(c, private.FolderInfo{StreamFile: &private.StreamFile{
			FileStream: src,
			Size:       uint64(size),
		}}, htmlTemplates.ContentType{Value: "application/octet-stream"})
	})
}

func waitClosed(t *testing.T, src *closeCounter) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); src.closed.Load() == 0; {
		if time.Now().After(deadline) {
			t.Fatal("stream was not closed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestServeFileStream(t *testing.T) {
	file := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
	cases := []struct {
		name    string
		src     io.Reader
		size    int
		want    []byte
		wantErr bool
	}{
		{name: "whole file", src: bytes.NewReader(file), size: len(file), want: file},
		{name: "empty file", src: bytes.NewReader(nil), size: 0, want: []byte{}},
		{name: "peer lost mid-file", src: io.MultiReader(bytes.NewReader(file[:1<<18]), iotest.ErrReader(errors.New("lost peer"))), size: len(file), wantErr: true},
		{name: "stream ends short", src: bytes.NewReader(file[:1<<18]), size: len(file), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := &closeCounter{Reader: tc.src}
			app := fiber.New(fiber.Config{DisableStartupMessage: true})
			serveStream(app, src, tc.size)

			resp, err := http.Get("http://" + listen(t, app))
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			if resp.StatusCode != fiber.StatusOK || resp.ContentLength != int64(tc.size) {
				t.Fatalf("status %d, content length %d, want 200 and %d", resp.StatusCode, resp.ContentLength, tc.size)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("cut file of %d bytes looked whole to the client", len(body))
				}
			} else if err != nil || !bytes.Equal(body, tc.want) {
				t.Fatalf("read %d bytes, err %v, want %d bytes", len(body), err, len(tc.want))
			}
			waitClosed(t, src)
		})
	}
}

func TestServeFileHeadClosesStream(t *testing.T) {
	src := &closeCounter{Reader: bytes.NewReader(make([]byte, 1<<20))}
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	serveStream(app, src, 1<<20)

	resp, err := http.Head("http://" + listen(t, app))
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != fiber.StatusOK || resp.ContentLength != 1<<20 {
		t.Fatalf("status %d, content length %d, want 200 and %d", resp.StatusCode, resp.ContentLength, 1<<20)
	}
	waitClosed(t, src)
}

func serveLocal(app *fiber.App, path string) {
	app.Get("/", func(c *fiber.Ctx) error {
		return (&handler{}).serveFile(c, private.FolderInfo{SingleFilePath: path},
			htmlTemplates.ContentType{Value: "application/octet-stream"})
	})
}

func TestServeFileLocal(t *testing.T) {
	file := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, file, 0o600); err != nil {
		t.Fatal(err)
	}
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	serveLocal(app, path)

	resp, err := http.Get("http://" + listen(t, app))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.ContentLength != int64(len(file)) || !bytes.Equal(body, file) {
		t.Fatalf("content length %d, read %d bytes, err %v, want %d bytes", resp.ContentLength, len(body), err, len(file))
	}
}

func TestServeFileStatError(t *testing.T) {
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	serveLocal(app, filepath.Join(notDir, "child"))

	resp, err := http.Get("http://" + listen(t, app))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != fiber.StatusInternalServerError {
		t.Fatalf("status %d, want 500", resp.StatusCode)
	}
}
