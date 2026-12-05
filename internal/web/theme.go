package web

import (
	"net/http"
	"net/url"
	"strings"
)

// Theme (spec §21): auto follows the OS (prefers-color-scheme), light and
// dark are fixed. The choice lives in a cookie so it works without
// JavaScript and before login; auto is the absence of the cookie.
const (
	themeCookie = "fedisum_theme"
	htmlOpen    = `<html lang="ja">`
)

func themeOf(r *http.Request) string {
	if c, err := r.Cookie(themeCookie); err == nil && (c.Value == "light" || c.Value == "dark") {
		return c.Value
	}
	return "auto"
}

// setTheme stores the choice and goes back to the page the form was on.
// Same-origin POSTs only (secure); a theme is not worth a CSRF token, and
// a forged one could only change colours.
func (s *Server) setTheme(w http.ResponseWriter, r *http.Request) {
	switch t := r.FormValue("t"); t {
	case "light", "dark":
		http.SetCookie(w, &http.Cookie{Name: themeCookie, Value: t, Path: "/", HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: 400 * 24 * 3600})
	case "auto":
		http.SetCookie(w, &http.Cookie{Name: themeCookie, Value: "", Path: "/", MaxAge: -1})
	default:
		http.Error(w, "bad theme", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, backTo(r), http.StatusSeeOther)
}

// backTo is the path of the same-origin page that posted the form (the
// Referer, which Referrer-Policy same-origin keeps for our own pages), or
// "/". Only the path and query are used, so it cannot leave the site (a
// proxy may rewrite Host, so the referer's host is not compared).
func backTo(r *http.Request) string {
	u, err := url.Parse(r.Referer())
	if err != nil || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return "/"
	}
	if u.RawQuery != "" {
		return u.Path + "?" + u.RawQuery
	}
	return u.Path
}
