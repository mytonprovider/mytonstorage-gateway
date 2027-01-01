package httpServer

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"

	"mytonstorage-gateway/pkg/models"
	v1 "mytonstorage-gateway/pkg/models/api/v1"
	"mytonstorage-gateway/pkg/models/private"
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
