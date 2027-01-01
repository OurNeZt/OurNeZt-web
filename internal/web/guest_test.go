package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/OurNeZt/ournezt-web/internal/config"
	"github.com/OurNeZt/ournezt-web/internal/core"
	pb "github.com/OurNeZt/ournezt-web/internal/gen/proto/ournezt/v1"
	"github.com/gin-gonic/gin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type guestStub struct {
	pb.GuestServiceClient
	created *pb.CreateGuestPlanRequest
	cleared bool
	problem codes.Code
}

const testGuestToken = "test-only-credential"

func (g *guestStub) CreateGuestPlan(_ context.Context, r *pb.CreateGuestPlanRequest, _ ...grpc.CallOption) (*pb.CreateGuestPlanResponse, error) {
	g.created = r
	return &pb.CreateGuestPlanResponse{Credential: testGuestToken, Plan: &pb.GuestPlan{AbsoluteExpiresUnix: time.Now().Add(2 * time.Hour).Unix()}}, nil
}
func (g *guestStub) ResolveGuestPlan(ctx context.Context, _ *pb.ResolveGuestPlanRequest, _ ...grpc.CallOption) (*pb.GuestPlan, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	if len(md.Get("x-guest-token")) != 1 || md.Get("x-guest-token")[0] != testGuestToken || len(md.Get("x-session-token")) != 0 {
		return nil, status.Error(codes.Unauthenticated, "unexpected token")
	}
	if g.problem != codes.OK {
		return nil, status.Error(g.problem, "private details")
	}
	return &pb.GuestPlan{FamilyId: "plan", Version: "plan.2", Example: true, IdleSeconds: 7200, ExpiresUnix: time.Now().Add(time.Hour).Unix(), AbsoluteExpiresUnix: time.Now().Add(2 * time.Hour).Unix()}, nil
}
func (g *guestStub) ClearGuestPlan(ctx context.Context, _ *pb.ClearGuestPlanRequest, _ ...grpc.CallOption) (*pb.ClearGuestPlanResponse, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	if len(md.Get("x-guest-version")) != 1 || md.Get("x-guest-version")[0] != "plan.2" {
		return nil, status.Error(codes.Aborted, "stale")
	}
	g.cleared = true
	return &pb.ClearGuestPlanResponse{}, nil
}

func guestHTTP(t *testing.T, h http.Handler, path string, form url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	if form != nil {
		req = httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		addCSRF(h, req)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if strings.Contains(w.Body.String()+w.Header().Get("Location"), testGuestToken) || strings.Contains(w.Body.String(), "private details") {
		t.Fatal("private information exposed")
	}
	return w
}

func guestResponseCookie(t *testing.T, w *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	var guest *http.Cookie
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == "ournezt_guest" {
			t.Fatal("legacy guest cookie issued")
		}
		if cookie.Name == "__Host-ournezt_guest" {
			if guest != nil || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" || cookie.Domain != "" {
				t.Fatal("duplicate or unprotected guest cookie")
			}
			guest = cookie
		}
	}
	if guest == nil {
		t.Fatalf("missing protected guest cookie, status %d", w.Code)
	}
	return guest
}

func TestGuestSetupAgeBounds(t *testing.T) {
	t.Chdir(filepath.Join("..", ".."))
	g := &guestStub{}
	router, err := NewRouter(config.Config{}, &core.Clients{Guest: g})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		input string
		want  int32
	}{
		{"", 30}, {"1", 1}, {"120", 120}, {" 42 ", 42},
		{"0", 0}, {"-1", 0}, {"121", 0}, {"1.5", 0}, {"abc", 0},
		{"2147483648", 0}, {"4294967297", 0}, {"9223372036854775808", 0},
	} {
		g.created = nil
		w := guestHTTP(t, router, "/start", url.Values{"age": {tc.input}}, nil)
		if tc.want == 0 {
			if w.Code != http.StatusBadRequest || g.created != nil {
				t.Fatalf("invalid age %q reached Core or returned %d", tc.input, w.Code)
			}
		} else if w.Code != http.StatusSeeOther || g.created.GetPerson().GetAge() != tc.want {
			t.Fatalf("age %q returned %d, want age %d", tc.input, w.Code, tc.want)
		}
	}
}

func TestGuestCookieAlwaysSecureInDevelopment(t *testing.T) {
	t.Chdir(filepath.Join("..", ".."))
	g := &guestStub{}
	router, err := NewRouter(config.Config{AppEnv: "development", CookieSecure: false}, &core.Clients{Guest: g})
	if err != nil {
		t.Fatal(err)
	}
	cookie := guestResponseCookie(t, guestHTTP(t, router, "/example", url.Values{}, nil))
	if cookie.MaxAge <= 0 || cookie.Value != testGuestToken {
		t.Fatal("missing credential or lifetime")
	}
	form := url.Values{"guest_version": {"plan.2"}, "confirm": {"delete-guest-plan"}}
	cleared := guestResponseCookie(t, guestHTTP(t, router, "/guest/clear", form, cookie))
	g.problem = codes.Unauthenticated
	expired := guestResponseCookie(t, guestHTTP(t, router, "/dashboard", nil, cookie))
	for _, deletion := range []*http.Cookie{cleared, expired} {
		if deletion.Value != "" || deletion.MaxAge != -1 {
			t.Fatal("guest cookie retained after clear or expiry")
		}
	}
}

func TestGuestWebLifecycle(t *testing.T) {
	t.Chdir(filepath.Join("..", ".."))
	g := &guestStub{}
	router, err := NewRouter(config.Config{CookieSecure: true, SessionCookieName: "session"}, &core.Clients{Guest: g, Auth: sessionClient(t, false, "user")})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/", "/start"} {
		w := guestHTTP(t, router, path, nil, nil)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "csrf_token") || g.created != nil {
			t.Fatal("entry created a plan or missing form")
		}
	}
	w := guestHTTP(t, router, "/start", url.Values{"gross_monthly_income": {"4321.09"}}, nil)
	cookie := guestResponseCookie(t, w)
	if cookie.MaxAge <= 0 || g.created.GetPerson().GrossMonthlyIncomeCents != 432109 || strings.Contains(w.Header().Get("Location"), "4321") {
		t.Fatal("partial setup")
	}
	if w = guestHTTP(t, router, w.Header().Get("Location"), nil, nil); w.Code != 410 || !strings.Contains(w.Body.String(), "cookies") {
		t.Fatal("missing cookie not explained")
	}
	for _, path := range []string{"/admin", "/families", "/profile", "/change-password"} {
		if w = guestHTTP(t, router, path, nil, cookie); w.Code != 302 || !strings.HasPrefix(w.Header().Get("Location"), "/login") {
			t.Fatal("guest reached", path)
		}
	}
	if w = guestHTTP(t, router, "/example", url.Values{}, cookie); w.Code != 409 || g.created.GetExample() {
		t.Fatal("silently mixed example")
	}
	w = guestHTTP(t, router, "/guest/clear", nil, cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Fictional example") || !strings.Contains(w.Body.String(), "2 hours") || !strings.Contains(w.Body.String(), "plan.2") {
		t.Fatal("missing guest state")
	}
	form := url.Values{"guest_version": {"plan.1"}, "confirm": {"delete-guest-plan"}}
	if w = guestHTTP(t, router, "/guest/clear", form, cookie); w.Code != 409 || g.cleared {
		t.Fatal("stale clear")
	}
	form.Set("guest_version", "plan.2")
	if w = guestHTTP(t, router, "/people", form, &http.Cookie{Name: "session", Value: "token"}); w.Code != 409 {
		t.Fatal("guest form replayed with account")
	}
	if w = guestHTTP(t, router, "/guest/clear", url.Values{"guest_version": {"plan.2"}}, cookie); w.Code != 400 || g.cleared {
		t.Fatal("missing confirmation")
	}
	g.problem = codes.Unavailable
	if w = guestHTTP(t, router, "/guest/clear", form, cookie); w.Code != 503 || g.cleared || strings.Contains(w.Header().Get("Set-Cookie"), "ournezt_guest") {
		t.Fatal("failure reported as clear")
	}
	g.problem = codes.OK
	if w = guestHTTP(t, router, "/guest/clear", form, cookie); w.Code != 303 || !g.cleared || guestResponseCookie(t, w).MaxAge != -1 {
		t.Fatal("clear failed")
	}
	g.problem = codes.Unauthenticated
	if w = guestHTTP(t, router, "/dashboard", nil, cookie); w.Code != 410 || strings.Contains(w.Body.String(), "Monthly snapshot") {
		t.Fatal("expiry presented results")
	}
}

// Run against a disposable migrated Core instance only.
func TestGuestJourneyWithCore(t *testing.T) {
	addr := os.Getenv("GUEST_TEST_CORE_ADDR")
	if addr == "" {
		t.Skip("set GUEST_TEST_CORE_ADDR for live Core")
	}
	t.Chdir(filepath.Join("..", ".."))
	cfg := config.Config{AppEnv: "development", CoreGRPCAddr: addr, CoreAllowInsecure: true, CookieSecure: true, RequestTimeout: 10 * time.Second}
	clients, err := core.NewClients(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := clients.Close(); err != nil {
			t.Error(err)
		}
	}()
	h, err := NewRouter(cfg, clients)
	if err != nil {
		t.Fatal(err)
	}
	w := guestHTTP(t, h, "/example", url.Values{}, nil)
	cookie := guestResponseCookie(t, w)
	get := func(path, match string) string {
		t.Helper()
		w := guestHTTP(t, h, path, nil, cookie)
		if w.Code != 200 || !strings.Contains(w.Body.String(), match) || !strings.Contains(w.Body.String(), "</html>") || strings.Contains(w.Body.String(), cookie.Value) {
			t.Fatalf("%s returned %d, missing %q or unsafe output", path, w.Code, match)
		}
		return w.Body.String()
	}
	get("/dashboard", "Maple Court")
	if strings.Contains(get("/people", "Alex"), "family_id=") {
		t.Fatal("guest link leaked plan context")
	}
	get("/people/new", "Add Profile")
	get("/housing/new", "purchase_price")
	get("/housing/checklist", "Checklist")
	get("/housing/compare", "Fern Grove")
	page := get("/housing", "Maple Court")
	find := func(pattern string) string {
		t.Helper()
		m := regexp.MustCompile(pattern).FindStringSubmatch(page)
		if len(m) < 2 {
			t.Fatal("missing", pattern)
		}
		return m[1]
	}
	home := find(`/housing/([a-f0-9-]{36})`)
	page = get("/housing/"+home, "guest_version")
	version := find(`name="guest_version" value="([^"]+)"`)
	form := url.Values{"guest_version": {version}, "notes": {"viewing feedback"}}
	path := "/housing/" + home + "/notes"
	if w = guestHTTP(t, h, path, form, cookie); w.Code != 302 || !strings.Contains(w.Header().Get("Location"), "saved") {
		t.Fatalf("notes %d", w.Code)
	}
	if w = guestHTTP(t, h, path, form, cookie); w.Code != 409 {
		t.Fatal("stale notes overwritten")
	}
	page = get("/housing/"+home, "viewing feedback")
	form = url.Values{"guest_version": {find(`name="guest_version" value="([^"]+)"`)}, "confirm": {"delete-guest-plan"}}
	if w = guestHTTP(t, h, "/guest/clear", form, cookie); w.Code != 303 {
		t.Fatal("clear failed")
	}
	if w = guestHTTP(t, h, "/dashboard", nil, cookie); w.Code != 410 {
		t.Fatal("revoked guest usable")
	}
	// A fresh, personal plan must never contain the example.
	w = guestHTTP(t, h, "/start", url.Values{"gross_monthly_income": {"4100"}, "monthly_expenses": {"1100.05"}}, nil)
	cookie = guestResponseCookie(t, w)
	page = get("/dashboard", "Monthly snapshot")
	if strings.Contains(page, "Maple Court") || strings.Contains(page, "Fictional example") {
		t.Fatal("mixed plans")
	}
	page = get("/people", "Me")
	save := func(path string, values url.Values) {
		t.Helper()
		values.Set("guest_version", find(`name="guest_version" value="([^"]+)"`))
		values.Set("family_id", find(`name="family_id" value="([^"]+)"`))
		w := guestHTTP(t, h, path, values, cookie)
		if w.Code != 302 || !strings.Contains(w.Header().Get("Location"), "flash=") {
			t.Fatalf("%s returned %d without success", path, w.Code)
		}
	}
	save("/people", url.Values{"name": {"Sam"}, "relationship_label": {"occupant"}, "employment_status": {"full_time_employee"}, "age": {"28"}, "cpf_oa": {"5100"}})
	get("/people", "Sam")
	page = get("/housing/new", "purchase_price")
	save("/housing", url.Values{"name": {"Garden Flat"}, "housing_type": {"resale_hdb"}, "unit_type": {"4-room"}, "purchase_price": {"400000"}, "loan_type": {"cash"}, "expected_key_collection_date": {"2030-06-01"}, "visible_on_dashboard": {"true"}})
	page = get("/housing", "Garden Flat")
	save("/housing/groups", url.Values{"name": {"Weekend visits"}})
	get("/housing", "Weekend visits")
	page = get("/housing/checklist", "Checklist")
	save("/housing/checklist", url.Values{"name": {"Transit"}, "display_order": {"1"}})
	page = get("/housing", "Garden Flat")
	home = find(`/housing/([a-f0-9-]{36})`)
	page = get("/housing/"+home, "Transit")
	answer := find(`action="(/housing/[a-f0-9-]+/evaluation/[a-f0-9-]+)"`)
	w = guestHTTP(t, h, answer, url.Values{"guest_version": {find(`name="guest_version" value="([^"]+)"`)}, "state": {"complete"}, "rating": {"4"}, "notes": {"Bus stop nearby"}}, cookie)
	if w.Code != 302 {
		t.Fatalf("evaluation: %d", w.Code)
	}
	page = get("/housing/"+home, "Bus stop nearby")
	form = url.Values{"guest_version": {find(`name="guest_version" value="([^"]+)"`)}, "confirm": {"delete-guest-plan"}}
	if w = guestHTTP(t, h, "/guest/clear", form, cookie); w.Code != 303 {
		t.Fatal("personal clear failed")
	}
}

type guestHistoryStub struct {
	pb.PersonServiceClient
	fail bool
}

func (g guestHistoryStub) ListIncomeHistoryByFamily(_ context.Context, r *pb.ListIncomeHistoryByFamilyRequest, _ ...grpc.CallOption) (*pb.ListIncomeHistoryByFamilyResponse, error) {
	if r.PageToken == "" {
		return &pb.ListIncomeHistoryByFamilyResponse{Entries: []*pb.IncomeHistoryEntry{{PersonId: "first"}}, NextPageToken: "next"}, nil
	}
	if g.fail || r.PageToken != "next" {
		return nil, status.Error(codes.Unavailable, "offline")
	}
	return &pb.ListIncomeHistoryByFamilyResponse{Entries: []*pb.IncomeHistoryEntry{{PersonId: "last"}}}, nil
}
func TestGuestIncomeHistoryPages(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/dashboard", nil)
	c.Set(userContextKey, &CurrentUser{Role: "guest"})
	app := App{clients: &core.Clients{Person: guestHistoryStub{}}}
	entries, err := app.incomeHistory(c, "family")
	if err != nil || len(entries) != 2 || entries[1].PersonId != "last" {
		t.Fatal("missing last page")
	}
	app.clients.Person = guestHistoryStub{fail: true}
	entries, err = app.incomeHistory(c, "family")
	if err == nil || entries != nil {
		t.Fatal("partial trend returned on failure")
	}
}
