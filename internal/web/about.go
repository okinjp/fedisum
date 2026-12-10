package web

import (
	"html/template"
	"net/http"
	"net/url"
	"strings"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
)

// aboutBot is the bot account linked from /about.
type aboutBot struct {
	Acct string // "@fedisum@misskey.example"
	URL  string // "https://misskey.example/@fedisum"
	At   string // "@fedisum", as written in a mention on its own server
}

// about serves /about: the purpose and how to use this instance (the
// built-in text, or web.about.text replacing that card only), the spec
// table made from the config, the bot account (bot mode,
// web.about.bot) and the operator (web.about.operator / links).
func (s *Server) about(w http.ResponseWriter, r *http.Request) {
	ab := s.Cfg.Web.About
	lim := s.Limits()
	data := map[string]any{
		"AppName":    s.Cfg.AppName,
		"Custom":     ab.Text != nil,
		"Text":       aboutParagraphs(ab.Text),
		"RunsPerDay": lim.RunsPerDay,
		"MaxDays":    lim.MaxPeriodDays,
		"ResultDays": s.resultDays(),
		"Home":       s.Cfg.IncludeHome == nil || *s.Cfg.IncludeHome,
		"AllLocal":   allLocal(s.Cfg.Providers),
		"Followers":  s.Cfg.IncludeFollowers && anyLocal(s.Cfg.Providers),
		"NoTraining": allNoTraining(s.Cfg.Providers),
		"Bot":        s.aboutBot(),
		"Group":      s.groupEnabled(),
		"Operator":   ab.Operator,
		"Links":      ab.Links,
	}
	s.render(w, r, "about.html", data)
}

// aboutBot returns the bot account to link, nil when there is no bot,
// web.about.bot is false, or the bot has not read its own name yet.
func (s *Server) aboutBot() *aboutBot {
	if s.Cfg.Bot == nil || !s.Cfg.Web.About.ShowBot() || s.BotUsername == nil {
		return nil
	}
	name := s.BotUsername()
	if name == "" {
		return nil
	}
	host := s.Cfg.Bot.Host
	return &aboutBot{Acct: "@" + name + "@" + host, URL: "https://" + host + "/@" + url.PathEscape(name), At: "@" + name}
}

// aboutParagraphs renders web.about.text: each paragraph escaped, its
// http(s) URLs as links and its newlines as <br>.
func aboutParagraphs(ps []string) []template.HTML {
	out := make([]template.HTML, 0, len(ps))
	for _, p := range ps {
		p = strings.TrimSpace(strings.ReplaceAll(p, "\r\n", "\n"))
		if p == "" {
			continue
		}
		lines := strings.Split(p, "\n")
		parts := make([]string, len(lines))
		for i, l := range lines {
			parts[i] = string(linkify(l))
		}
		out = append(out, template.HTML(strings.Join(parts, "<br>")))
	}
	return out
}

func allLocal(ps []llm.ProviderConfig) bool {
	if len(ps) == 0 {
		return false
	}
	for _, p := range ps {
		if !p.Local {
			return false
		}
	}
	return true
}

func anyLocal(ps []llm.ProviderConfig) bool {
	for _, p := range ps {
		if p.Local {
			return true
		}
	}
	return false
}

// allNoTraining reports whether every provider declares no_training,
// in which case /about omits the preventAiLearning caveat.
func allNoTraining(ps []llm.ProviderConfig) bool {
	if len(ps) == 0 {
		return false
	}
	for _, p := range ps {
		if !p.NoTraining {
			return false
		}
	}
	return true
}
