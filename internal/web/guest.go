package web

import (
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/OurNeZt/ournezt-web/internal/core"
	pb "github.com/OurNeZt/ournezt-web/internal/gen/proto/ournezt/v1"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/csrf"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
)

const guestTokenKey = "guest_token"
const guestViewKey = "guest_view"
const guestCookieName = "__Host-ournezt_guest"

type guestView struct {
	Plan                   *pb.GuestPlan
	Expires, Maximum, Idle string
}

func guestFrom(c *gin.Context) *guestView {
	v, _ := c.Get(guestViewKey)
	g, _ := v.(*guestView)
	return g
}

func formFields(c *gin.Context) template.HTML {
	fields := csrf.TemplateField(c.Request)
	if g := guestFrom(c); g != nil {
		// The version is a public concurrency check, never the bearer credential.
		fields += template.HTML(`<input type="hidden" name="guest_version" value="` + template.HTMLEscapeString(g.Plan.Version) + `">`)
	}
	return fields
}

// Guest credentials always use the same secure, host-only scope, including
// when expiring the cookie. Account session settings cannot downgrade it.
func setGuestCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     guestCookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func guestTime(seconds int64) string {
	return time.Unix(seconds, 0).In(time.FixedZone("SGT", 8*3600)).Format("2 Jan 2006, 3:04 pm MST")
}

func guestIdle(seconds int64) string {
	if seconds == 86400 {
		return "1 day"
	}
	if seconds%86400 == 0 {
		return fmt.Sprintf("%d days", seconds/86400)
	}
	if seconds == 3600 {
		return "1 hour"
	}
	if seconds%3600 == 0 {
		return fmt.Sprintf("%d hours", seconds/3600)
	}
	return (time.Duration(seconds) * time.Second).String()
}

func guestMessage(c *gin.Context, code int, title, message string) {
	c.Abort()
	c.HTML(code, "guest_message", ViewData{Title: title, Data: message, CSPNonce: c.GetString(cspNonceKey)})
}

func (a *App) guestProblem(c *gin.Context, code codes.Code) {
	switch code {
	case codes.Unauthenticated:
		setGuestCookie(c.Writer, "", -1)
		guestMessage(c, 410, "Guest plan unavailable", "This plan expired or was cleared. You can start a new plan.")
	case codes.Aborted:
		guestMessage(c, 409, "Your plan changed", "Another tab changed the plan or you switched sessions. This form was not saved. Reopen your plan and review the latest changes.")
	case codes.ResourceExhausted:
		guestMessage(c, 429, "Planning limit reached", "This change was not saved. Check the size of your plan or try again later.")
	case codes.InvalidArgument, codes.PermissionDenied, codes.NotFound, codes.AlreadyExists:
		guestMessage(c, 400, "Check your plan", "We could not complete this request. Go back and check the selected item and your inputs.")
	default:
		guestMessage(c, 503, "Planning service unavailable", "We could not confirm the result. Reopen your plan to check what was saved before trying again.")
	}
}

func (a *App) guestRequestFailed(c *gin.Context) bool {
	if guestFrom(c) == nil {
		return false
	}
	code := core.RequestFailure(c.Request.Context())
	if code == codes.OK {
		return false
	}
	if !a.renderCoreFailure(c, code) {
		a.guestProblem(c, code)
	}
	return true
}

func (a *App) planRedirect(c *gin.Context, target string) {
	if a.guestRequestFailed(c) {
		return
	}
	if guestFrom(c) != nil {
		u, err := url.Parse(target)
		if err != nil || u.IsAbs() || u.Host != "" {
			a.guestProblem(c, codes.InvalidArgument)
			return
		}
		q := u.Query()
		q.Del("family_id")
		if q.Has("error") {
			q.Set("error", "We could not complete that request. Check your inputs and try again.")
		}
		u.RawQuery = q.Encode()
		target = u.String()
	}
	c.Redirect(http.StatusFound, target)
}

// Only public and solo routes opt into this loader. An account session always
// takes precedence and a guest form cannot be replayed against an account.
func (a *App) guestAccess(planning bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		version := c.PostForm("guest_version")
		post := c.Request.Method == http.MethodPost
		if userFromContext(c) != nil {
			if version != "" || (!planning && post) {
				a.guestProblem(c, codes.Aborted)
				return
			}
			c.Next()
			return
		}
		cookie, err := c.Request.Cookie(guestCookieName)
		if err != nil || cookie.Value == "" {
			if version != "" || (planning && c.Request.Method == http.MethodGet && c.Request.URL.Path == "/dashboard" && c.Query("started") == "1") {
				guestMessage(c, 410, "Guest cookie missing", "Enable first-party cookies to use this browser. A cleared cookie cannot be restored. Any plan already created will expire automatically.")
				return
			}
			c.Next()
			return
		}
		ctx := metadata.AppendToOutgoingContext(c.Request.Context(), "x-guest-token", cookie.Value)
		p, err := a.clients.Guest.ResolveGuestPlan(ctx, &pb.ResolveGuestPlanRequest{})
		if err != nil {
			a.guestProblem(c, grpcCode(err))
			return
		}
		if p.GetFamilyId() == "" || p.GetVersion() == "" {
			a.guestProblem(c, codes.Internal)
			return
		}
		if post && (!planning || version != p.Version) {
			a.guestProblem(c, codes.Aborted)
			return
		}
		if !planning {
			c.Redirect(303, "/dashboard")
			c.Abort()
			return
		}
		if id := c.PostForm("family_id"); id != "" && id != p.FamilyId {
			a.guestProblem(c, codes.Aborted)
			return
		}
		c.Set(guestTokenKey, cookie.Value)
		c.Set(guestViewKey, &guestView{p, guestTime(p.ExpiresUnix), guestTime(p.AbsoluteExpiresUnix), guestIdle(p.IdleSeconds)})
		c.Set(userContextKey, &CurrentUser{Role: "guest"})
		c.Next()
	}
}

func (a *App) planningFamilies(c *gin.Context) (*pb.ListUserFamiliesResponse, error) {
	if g := guestFrom(c); g != nil {
		return &pb.ListUserFamiliesResponse{Families: []*pb.Family{{Id: g.Plan.FamilyId, Name: "Guest plan"}}}, nil
	}
	return a.clients.Family.ListUserFamilies(a.grpcContext(c), &pb.ListUserFamiliesRequest{UserId: userFromContext(c).ID})
}

func planningFamilyID(c *gin.Context) string {
	if g := guestFrom(c); g != nil {
		return g.Plan.FamilyId
	}
	return strings.TrimSpace(c.Query("family_id"))
}

func (a *App) startGuest(c *gin.Context) {
	if userFromContext(c) != nil {
		a.home(c)
		return
	}
	a.render(c, "guest_setup", "Start planning", nil)
}

var setupMoney = regexp.MustCompile(`^[0-9]{1,9}(\.[0-9]{1,2})?$`)

func (a *App) createGuest(c *gin.Context) {
	req := &pb.CreateGuestPlanRequest{}
	if c.Request.URL.Path == "/example" {
		req.Start = &pb.CreateGuestPlanRequest_Example{Example: true}
	} else {
		for _, field := range []string{"gross_monthly_income", "monthly_expenses", "cash_savings", "cpf_oa"} {
			if v := strings.TrimSpace(c.PostForm(field)); v != "" && !setupMoney.MatchString(v) {
				a.guestProblem(c, codes.InvalidArgument)
				return
			}
		}
		age := int32(30)
		if v := strings.TrimSpace(c.PostForm("age")); v != "" {
			parsed, err := strconv.ParseInt(v, 10, 32)
			if err != nil || parsed < 1 || parsed > 120 {
				a.guestProblem(c, codes.InvalidArgument)
				return
			}
			age = int32(parsed)
		}
		req.Start = &pb.CreateGuestPlanRequest_Person{Person: &pb.PersonProfile{
			Name:                    "Me",
			RelationshipLabel:       "occupant",
			Age:                     age,
			EmploymentStatus:        "full_time_employee",
			GrossMonthlyIncomeCents: parseMoneyCents(c.PostForm("gross_monthly_income")),
			MonthlyExpensesCents:    parseMoneyCents(c.PostForm("monthly_expenses")),
			CashSavingsCents:        parseMoneyCents(c.PostForm("cash_savings")),
			CpfOaCents:              parseMoneyCents(c.PostForm("cpf_oa")),
		}}
	}
	resp, err := a.clients.Guest.CreateGuestPlan(c.Request.Context(), req)
	if err != nil {
		a.guestProblem(c, grpcCode(err))
		return
	}
	remaining := time.Until(time.Unix(resp.GetPlan().GetAbsoluteExpiresUnix(), 0))
	if remaining < time.Second || resp.GetCredential() == "" {
		a.guestProblem(c, codes.Internal)
		return
	}
	setGuestCookie(c.Writer, resp.Credential, int(remaining/time.Second))
	c.Redirect(http.StatusSeeOther, "/dashboard?started=1")
}

func (a *App) clearGuest(c *gin.Context) {
	if guestFrom(c) == nil {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	if c.Request.Method == http.MethodGet {
		a.render(c, "guest_clear", "Clear this guest plan", nil)
		return
	}
	if c.PostForm("confirm") != "delete-guest-plan" {
		a.guestProblem(c, codes.InvalidArgument)
		return
	}
	if _, err := a.clients.Guest.ClearGuestPlan(a.grpcContext(c), &pb.ClearGuestPlanRequest{}); err != nil {
		a.guestProblem(c, grpcCode(err))
		return
	}
	setGuestCookie(c.Writer, "", -1)
	c.Redirect(http.StatusSeeOther, "/?flash=Guest+plan+cleared")
}
