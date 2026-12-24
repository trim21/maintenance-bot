package bot

import (
	"net/http"

	"github.com/rs/zerolog/log"
)

type landingPageView struct {
	Slug             string
	DashboardEnabled bool
	Login            string
}

type setupPageView struct {
	InstallationID   string
	DashboardEnabled bool
	Login            string
}

func (s *Server) appSlug() string {
	if s.cfg.AppSlug != "" {
		return s.cfg.AppSlug
	}
	return "maintenance-bot"
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request, dash *dashboard) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	view := landingPageView{
		Slug:             s.appSlug(),
		DashboardEnabled: dash != nil,
	}
	if dash != nil {
		if login, ok := dash.currentLogin(r); ok {
			view.Login = login
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = dashboardTemplates.ExecuteTemplate(w, "index.html", view)
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request, dash *dashboard) {
	installationID := r.URL.Query().Get("installation_id")
	if installationID != "" {
		log.Info().Str("installation_id", installationID).Str("action", r.URL.Query().Get("setup_action")).Msg("github app installed")
	}
	view := setupPageView{
		InstallationID:   installationID,
		DashboardEnabled: dash != nil,
	}
	if dash != nil {
		if login, ok := dash.currentLogin(r); ok {
			view.Login = login
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = dashboardTemplates.ExecuteTemplate(w, "setup.html", view)
}
