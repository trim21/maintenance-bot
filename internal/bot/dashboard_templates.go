package bot

import (
	"embed"
	"html"
	"html/template"
	"net/http"
	"strings"

	"github.com/trim21/maintenance-bot/internal/rules"
)

//go:embed templates/*.html
var dashboardTemplateFS embed.FS

//go:embed templates/style.css
var dashboardStyleCSS []byte

var dashboardFuncs = template.FuncMap{
	"describeActions": rules.DescribeActions,
	"renderCondition": renderConditionTree,
	"safeURL": func(raw string) string {
		if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") {
			return raw
		}
		return ""
	},
}

var dashboardTemplates = template.Must(template.New("dashboard").Funcs(dashboardFuncs).ParseFS(dashboardTemplateFS, "templates/*.html"))

func (d *dashboard) handleStyle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write(dashboardStyleCSS)
}

func renderConditionTree(res rules.ConditionResult) template.HTML {
	var b strings.Builder
	renderConditionNode(&b, res)
	return template.HTML(b.String())
}

func renderConditionNode(b *strings.Builder, res rules.ConditionResult) {
	status := "fail"
	label := "FAIL"
	if res.Matched {
		status = "pass"
		label = "PASS"
	}
	_, _ = b.WriteString(`<ul class="condition-tree"><li><span class="cond ` + status + `">` + label + `</span> `)
	if len(res.Children) > 0 {
		_, _ = b.WriteString(`<span class="cond-group">` + html.EscapeString(res.Text) + `</span>`)
		for _, child := range res.Children {
			renderConditionNode(b, child)
		}
	} else {
		_, _ = b.WriteString(`<code>` + html.EscapeString(res.Text) + `</code>`)
	}
	_, _ = b.WriteString(`</li></ul>`)
}
