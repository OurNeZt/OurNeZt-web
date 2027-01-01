package web

import (
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"path/filepath"
	"sort"

	"github.com/OurNeZt/ournezt-web/internal/authlimit"
	"github.com/OurNeZt/ournezt-web/internal/config"
	"github.com/OurNeZt/ournezt-web/internal/core"
	"github.com/gin-gonic/gin"
)

type App struct {
	cfg        config.Config
	clients    *core.Clients
	authLimits *authlimit.Limiter
}

type CurrentUser struct {
	ID                 string
	Email              string
	DisplayName        string
	Role               string
	MustChangePassword bool
}

type ViewData struct {
	Guest             *guestView
	CSPNonce          string
	CSRFField         template.HTML
	Title             string
	CurrentPath       string
	User              *CurrentUser
	Error             string
	Flash             string
	MaintenanceNotice *MaintenanceNotice
	Data              any
}

const userContextKey = "current_user"
const tokenContextKey = "session_token"

func NewRouter(cfg config.Config, clients *core.Clients) (*gin.Engine, error) {
	app := &App{cfg: cfg, clients: clients, authLimits: authlimit.New(cfg.AuthLimits)}
	csrfMiddleware, err := app.csrfProtection()
	if err != nil {
		return nil, err
	}

	if cfg.AppEnv == "production" {
		gin.SetMode(gin.ReleaseMode)
	}

	r := gin.New()
	if err := r.SetTrustedProxies(cfg.TrustedProxies); err != nil {
		return nil, fmt.Errorf("configure trusted proxies: %w", err)
	}
	// Avoid logging request URLs or dumping cookies during panic recovery.
	r.Use(gin.LoggerWithFormatter(func(p gin.LogFormatterParams) string {
		return fmt.Sprintf("%s %d %s\n", p.Method, p.StatusCode, p.Latency)
	}), gin.RecoveryWithWriter(io.Discard))
	r.Use(securityHeaders())
	r.Use(app.authTrafficLimit())
	r.Use(app.requestBodyLimit())
	r.Use(csrfMiddleware)
	r.Use(app.coreRequestDeadline())
	r.Use(app.sessionLoader())

	tpl, err := parseTemplates("templates")
	if err != nil {
		return nil, err
	}
	r.SetHTMLTemplate(tpl)
	r.Static("/static", "./static")

	public := r.Group("/", app.guestAccess(false))
	public.GET("/", app.home)
	public.GET("/start", app.startGuest)
	public.POST("/start", app.createGuest)
	public.POST("/example", app.createGuest)
	plan := r.Group("/", app.guestAccess(true), app.requireAuth())
	plan.GET("/faq", app.faq)
	plan.Use(app.requirePasswordChanged())
	plan.GET("/dashboard", app.dashboard)
	solo := plan.Group("/", app.requireStandardUser())
	solo.GET("/guest/clear", app.clearGuest)
	solo.POST("/guest/clear", app.clearGuest)
	r.GET("/login", app.showLogin)
	r.GET("/bootstrap-admin-help", app.bootstrapAdminHelp)
	r.POST("/login", app.authAccountLimit(), app.login)
	r.POST("/logout", app.logout)

	authed := r.Group("/")
	authed.Use(app.requireAuth())
	authed.GET("/change-password", app.showChangePassword)
	authed.POST("/change-password", app.authAccountLimit(), app.changePassword)

	protected := authed.Group("/")
	protected.Use(app.requirePasswordChanged())

	admin := protected.Group("/admin")
	admin.Use(app.requireAdmin())
	admin.GET("", app.adminHome)
	admin.GET("/users", app.adminUsers)
	admin.POST("/users", app.authAccountLimit(), app.adminCreateUser)
	admin.POST("/users/:id/disable", app.adminDisableUser)

	member := protected.Group("/")
	member.Use(app.requireStandardUser())
	member.GET("/families", app.families)
	member.GET("/families/new", app.newFamily)
	member.POST("/families", app.createFamily)
	member.GET("/families/:id", app.familyDetail)
	member.POST("/families/join", app.joinFamily)
	member.POST("/families/:id/invite-code/regenerate", app.regenerateFamilyCode)
	solo.GET("/people", app.people)
	solo.GET("/people/new", app.newPerson)
	solo.POST("/people", app.createPerson)
	solo.GET("/people/:id/edit", app.editPerson)
	solo.POST("/people/:id", app.updatePerson)
	solo.POST("/people/:id/delete", app.deletePerson)
	member.GET("/profile", app.profile)
	member.POST("/profile/account", app.profileUpdateAccount)
	member.POST("/profile/password", app.authAccountLimit(), app.profileChangePassword)
	member.GET("/profile/person/:id/edit", app.profileEditSelfPerson)
	member.POST("/profile/person/:id", app.profileUpdateSelfPerson)
	member.GET("/profile/person/new", app.profileNewSelfPerson)
	member.POST("/profile/person", app.profileCreateSelfPerson)
	solo.GET("/housing", app.housing)
	solo.GET("/housing/new", app.newHousing)
	solo.GET("/housing/checklist", app.housingChecklist)
	solo.POST("/housing/checklist", app.saveHousingCriterion)
	solo.POST("/housing/checklist/:criterion_id", app.saveHousingCriterion)
	solo.POST("/housing/checklist/:criterion_id/delete", app.deleteHousingCriterion)
	solo.POST("/housing/:id/evaluation/:criterion_id", app.saveHousingAnswer)
	solo.POST("/housing", app.createHousing)
	solo.POST("/housing/groups", app.createHousingGroup)
	solo.POST("/housing/groups/:id", app.updateHousingGroup)
	solo.POST("/housing/groups/:id/delete", app.deleteHousingGroup)
	solo.POST("/housing/groups/:id/visibility", app.updateHousingGroupVisibility)
	solo.GET("/housing/:id", app.housingDetail)
	solo.GET("/housing/:id/edit", app.editHousing)
	solo.POST("/housing/:id", app.updateHousing)
	solo.POST("/housing/:id/notes", app.saveHousingNotes)
	solo.POST("/housing/:id/group", app.assignHousingGroup)
	solo.POST("/housing/:id/visibility", app.updateHousingVisibility)
	solo.POST("/housing/:id/delete", app.deleteHousing)
	solo.GET("/housing/compare", app.compareHousing)
	member.GET("/settings", app.settings)

	return r, nil
}

func parseTemplates(root string) (*template.Template, error) {
	paths := make([]string, 0, 32)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if filepath.Ext(path) == ".tmpl" {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	tpl := template.New("ournezt-web").Funcs(template.FuncMap{
		"cents":                       centsString,
		"navActive":                   navActive,
		"evaluationScore":             evaluationScore,
		"evaluationColor":             evaluationColor,
		"criterionWeight":             criterionWeight,
		"checklistPosition":           func(order int32) int32 { return order + 1 },
		"evaluationRows":              evaluationRows,
		"moneyInput":                  centsInputString,
		"bpsInput":                    bpsInputString,
		"eqFold":                      eqFold,
		"ratingLabel":                 housingRatingLabel,
		"housingTooltip":              housingTooltip,
		"housingTooltipSupportingTip": housingTooltipSupportingTip,
		"housingTooltipSeeMoreLabel":  housingTooltipSeeMoreLabel,
		"housingTooltipSeeMoreURL":    housingTooltipSeeMoreURL,
		"tooltipAriaLabel":            tooltipAriaLabel,
		"dict":                        dict,
		"monthsToYears":               monthsToYears,
	})
	return tpl.ParseFiles(paths...)
}
