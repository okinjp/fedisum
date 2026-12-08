package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/mfm"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
)

// Downloads of a summary page (GET /s/{pid}?dl=md|json). They go through
// the same access checks as the page and are built from the same view. Only
// what the page shows is exported.

// exportFormats maps ?dl= to the file extension and content type.
var exportFormats = map[string][2]string{
	"md":   {"md", "text/markdown; charset=utf-8"},
	"json": {"json", "application/json; charset=utf-8"},
}

// ExportVersion is the "version" of the JSON download.
const ExportVersion = 1

type exportNote struct {
	Author  string `json:"author"`
	URL     string `json:"url"`
	Excerpt string `json:"excerpt"`
	CW      bool   `json:"cw,omitempty"`
	// Conversation: notes in the reply chain this note heads (0 = single)
	Conversation int `json:"conversation,omitempty"`
}

type exportTopic struct {
	Title      string       `json:"title"`
	Importance int          `json:"importance"`
	Summary    string       `json:"summary"`
	Notes      []exportNote `json:"notes"`
}

type exportNotable struct {
	Note   exportNote `json:"note"`
	Reason string     `json:"reason"`
}

type exportDoc struct {
	Version int `json:"version"`
	// ID, Zatsu and ZatsuShorts are set only by the API
	// (GET /api/v1/summaries/{pid}); downloads leave them out.
	ID          string   `json:"id,omitempty"`
	Zatsu       string   `json:"zatsu,omitempty"`
	ZatsuShorts []string `json:"zatsu_shorts,omitempty"`
	Account     string   `json:"account"`
	// Target is what was summarized ("htl" / "ltl" / "both" / "group");
	// Sources is each fetch source's outcome.
	Target    string                `json:"target"`
	Sources   []pipeline.SourceStat `json:"sources,omitempty"`
	Since     string                `json:"since"`
	Until     string                `json:"until"`
	Made      string                `json:"made"`
	Expires   string                `json:"expires"`
	Headline  string                `json:"headline"`
	Topics    []exportTopic         `json:"topics"`
	Notable   []exportNotable       `json:"notable"`
	Mentions  []exportNote          `json:"mentions,omitempty"`
	Fetched   int                   `json:"fetched"`
	Summarize int                   `json:"summarized"`
	// FeedFrom: the home timeline held nothing older than this (the
	// period's earlier part is missing); absent when it reached the start.
	FeedFrom string `json:"feed_from,omitempty"`
}

func exNote(n pipeline.NoteRef) exportNote {
	return exportNote{Author: n.Author, URL: n.URL, Excerpt: mfm.UndefuseExcerpt(n.Excerpt), CW: n.CW, Conversation: n.ConvSize()}
}

func rfc(ms int64) string { return time.UnixMilli(ms).In(time.Local).Format(time.RFC3339) }

func buildExport(v *summaryView) exportDoc {
	target := v.Target
	if target == "" {
		target = "htl"
	}
	d := exportDoc{Version: ExportVersion, Account: v.Account, Target: target, Sources: v.Sources,
		Since: rfc(v.Period.SinceMs), Until: rfc(v.Period.UntilMs), Made: rfc(v.MadeMs), Expires: rfc(v.ExpiresMs),
		Headline: v.Headline, Topics: []exportTopic{}, Notable: []exportNotable{},
		Fetched: v.Stats.Fetched, Summarize: v.Stats.Summarized}
	if v.Stats.FeedFromMs > 0 {
		d.FeedFrom = rfc(v.Stats.FeedFromMs)
	}
	for _, t := range v.Topics {
		et := exportTopic{Title: t.Title, Importance: t.Importance, Summary: t.Summary, Notes: []exportNote{}}
		for _, n := range t.Notes {
			et.Notes = append(et.Notes, exNote(n))
		}
		d.Topics = append(d.Topics, et)
	}
	for _, n := range v.Notable {
		d.Notable = append(d.Notable, exportNotable{Note: exNote(n.Note), Reason: n.Reason})
	}
	d.Mentions = []exportNote{}
	for _, n := range v.Mentions {
		d.Mentions = append(d.Mentions, exNote(n))
	}
	return d
}

// mdEscape keeps note text from turning into Markdown links, emphasis or
// HTML in the downloaded file.
var mdEscaper = strings.NewReplacer(`\`, `\\`, "`", "\\`", "*", `\*`, "[", `\[`, "]", `\]`, "<", `\<`, ">", `\>`, "#", `\#`, "|", `\|`)

func mdEscape(s string) string { return mdEscaper.Replace(oneLine(s)) }

// oneLine folds line breaks so one item stays one Markdown line.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// mdLLM is LLM text: its **bold** is kept, everything else escaped.
func mdLLM(s string) string {
	parts := strings.Split(oneLine(s), "**")
	if len(parts)%2 == 0 { // unbalanced: escape it all
		return mdEscape(s)
	}
	for i := range parts {
		parts[i] = mdEscape(parts[i])
		if i%2 == 1 && parts[i] != "" {
			parts[i] = "**" + parts[i] + "**"
		}
	}
	return strings.Join(parts, "")
}

func mdNote(b *strings.Builder, n exportNote) {
	fmt.Fprintf(b, "[%s](<%s>)", mdEscape(n.Author), strings.ReplaceAll(n.URL, ">", "%3E"))
	if n.Excerpt != "" {
		ex := mdEscape(n.Excerpt)
		if n.CW {
			ex = "〔CW〕" + ex
		}
		b.WriteString(" " + ex)
	}
	if n.Conversation > 0 {
		fmt.Fprintf(b, "(会話 %d件)", n.Conversation)
	}
}

func renderMarkdown(d exportDoc) string {
	var b strings.Builder
	short := func(s string) string { t, _ := time.Parse(time.RFC3339, s); return t.Format("2006-01-02 15:04") }
	b.WriteString("# 不在中のまとめ\n\n")
	fmt.Fprintf(&b, "- アカウント: %s\n- 対象: %s\n- 期間: %s 〜 %s\n- 作成: %s\n- %d件中 %d件を要約\n\n", mdEscape(d.Account), targetLabel(d.Target), short(d.Since), short(d.Until), short(d.Made), d.Fetched, d.Summarize)
	if d.FeedFrom != "" {
		fmt.Fprintf(&b, "%s より前のノートは、サーバーのホームタイムラインに残っていなかったため含まれていません。\n\n", short(d.FeedFrom))
	}
	b.WriteString(mdLLM(d.Headline) + "\n")
	if len(d.Topics) > 0 {
		b.WriteString("\n## 目次\n\n")
		for i, t := range d.Topics {
			fmt.Fprintf(&b, "%d. %s %s\n", i+1, mdLLM(t.Title), stars(t.Importance))
		}
	}
	for _, t := range d.Topics {
		fmt.Fprintf(&b, "\n## %s %s\n\n%s\n\n", mdLLM(t.Title), stars(t.Importance), mdLLM(t.Summary))
		for _, n := range t.Notes {
			b.WriteString("- ")
			mdNote(&b, n)
			b.WriteString("\n")
		}
	}
	if len(d.Notable) > 0 {
		b.WriteString("\n## 見逃すと惜しいノート\n\n")
		for _, n := range d.Notable {
			b.WriteString("- ")
			mdNote(&b, n.Note)
			b.WriteString(" — " + mdLLM(n.Reason) + "\n")
		}
	}
	fmt.Fprintf(&b, "\n## あなた宛てのメンション(%d件)\n\n", len(d.Mentions))
	if len(d.Mentions) == 0 {
		b.WriteString("ありません\n")
	}
	for _, n := range d.Mentions {
		b.WriteString("- ")
		mdNote(&b, n)
		b.WriteString("\n")
	}
	return b.String()
}

func stars(n int) string {
	if n < 0 {
		n = 0
	}
	if n > 5 {
		n = 5
	}
	return strings.Repeat("●", n) + strings.Repeat("○", 5-n)
}

// writeExport answers a download; ok is false for an unknown ?dl= value.
func writeExport(w http.ResponseWriter, v *summaryView, format string) bool {
	f, ok := exportFormats[format]
	if !ok {
		return false
	}
	d := buildExport(v)
	var body []byte
	if format == "json" {
		body, _ = json.MarshalIndent(d, "", "  ")
		body = append(body, '\n')
	} else {
		body = []byte(renderMarkdown(d))
	}
	name := "fedisum-" + time.UnixMilli(v.MadeMs).In(time.Local).Format("20060102-1504") + "." + f[0]
	w.Header().Set("Content-Type", f[1])
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(body)
	return true
}
