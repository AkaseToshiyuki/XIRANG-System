package mailnotify

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
)

var customRuleID = regexp.MustCompile(`^rule_[a-zA-Z0-9_-]{1,64}$`)
var placeholder = regexp.MustCompile(`\{([a-zA-Z][a-zA-Z0-9_]*)\}`)

func validateRules(c domain.MailSettings) error {
	defaults := domain.DefaultMailSettings().Templates
	if len(c.Templates) > 64 {
		return identity.ErrInvalid
	}
	for id := range defaults {
		if _, ok := c.Templates[id]; !ok {
			return identity.ErrInvalid
		}
	}
	for id, t := range c.Templates {
		kind := t.Event(id)
		if _, ok := defaults[kind]; !ok {
			return identity.ErrInvalid
		}
		if _, builtin := defaults[id]; builtin {
			if kind != id {
				return identity.ErrInvalid
			}
		} else if !customRuleID.MatchString(id) || strings.TrimSpace(t.Name) == "" {
			return identity.ErrInvalid
		}
		if utf8.RuneCountInString(t.Name) > 80 || len(t.GroupIDs) > 64 || strings.TrimSpace(t.Subject) == "" || utf8.RuneCountInString(t.Subject) > 160 || strings.ContainsAny(t.Subject, "\r\n") || strings.Contains(t.Subject, "{message}") || strings.TrimSpace(t.Body) == "" || utf8.RuneCountInString(t.Body) > 8000 {
			return identity.ErrInvalid
		}
		for _, m := range placeholder.FindAllStringSubmatch(t.Subject+"\n"+t.Body, -1) {
			if m[1] != "name" && m[1] != "message" && m[1] != "title" && !slices.Contains(domain.MailFields[kind], m[1]) {
				return identity.ErrInvalid
			}
		}
		if kind == domain.MailTemperature && (t.TemperatureC < 1 || t.TemperatureC > 200) {
			return identity.ErrInvalid
		}
		if (kind == domain.MailTemperature || kind == domain.MailOffline) && (t.DurationMinutes < 1 || t.DurationMinutes > 1440) {
			return identity.ErrInvalid
		}
		if t.FreePercent < 0 || t.FreePercent > 99 {
			return identity.ErrInvalid
		}
		if c.Enabled && t.Enabled && !domain.MailForAccount(kind) && len(t.GroupIDs) == 0 && c.AdminEmail == "" {
			return identity.ErrInvalid
		}
	}
	return nil
}
