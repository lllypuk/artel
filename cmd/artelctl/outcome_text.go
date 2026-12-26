package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	outputFormatJSON = "json"
	outputFormatText = "text"

	localDeliveryNotice = "Поставка: локальная ревизия Git, изменения не опубликованы."
)

var (
	outcomeANSIOSC = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	outcomeANSIDCS = regexp.MustCompile(`\x1b[P^_X][^\x07\x1b]*(?:\x07|\x1b\\)`)
	outcomeANSICSI = regexp.MustCompile(`(?:\x1b\[|\x{009b})[0-9;?]*[ -/]*[@-~]`)
	outcomeANSIEsc = regexp.MustCompile(`\x1b[@-Z\\-_]`)
)

func validOutputFormat(format string) bool {
	return format == outputFormatJSON || format == outputFormatText
}

func decodeOutcomeJSON(data []byte, out *domain.RequestOutcome) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil || dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid API response")
	}
	return nil
}

func stripOutcomeANSI(s string) string {
	s = outcomeANSIOSC.ReplaceAllString(s, "")
	s = outcomeANSIDCS.ReplaceAllString(s, "")
	s = outcomeANSICSI.ReplaceAllString(s, "")
	return outcomeANSIEsc.ReplaceAllString(s, "")
}

func isStrippedOutcomeRune(r rune) bool {
	if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
		return true
	}
	switch {
	case r == 0x061c, r == 0xfeff:
		return true
	case r >= 0x200b && r <= 0x200f:
		return true
	case r >= 0x202a && r <= 0x202e:
		return true
	case r >= 0x2066 && r <= 0x2069:
		return true
	default:
		return unicode.Is(unicode.Cf, r) && r != 0x200d
	}
}

func sanitizeOutcomeMultiline(raw string) string {
	s := strings.ToValidUTF8(raw, "\uFFFD")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\u2028", "\n")
	s = strings.ReplaceAll(s, "\u2029", "\n")
	s = stripOutcomeANSI(s)

	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\n' || r == '\t' {
			b.WriteRune(r)
			continue
		}
		if isStrippedOutcomeRune(r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimRight(b.String(), "\n")
}

func sanitizeOutcomeInline(raw string) string {
	s := strings.ToValidUTF8(raw, "\uFFFD")
	s = stripOutcomeANSI(s)

	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\r' || r == '\n' || r == '\t' || r == '\u2028' || r == '\u2029':
			b.WriteByte(' ')
		case isStrippedOutcomeRune(r):
			continue
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

func formatOutcomeProgressLines(p *domain.RequestProgressSummary) []string {
	if p == nil {
		return nil
	}
	lines := []string{
		"Приёмка карточек: " + string(p.CardsAcceptance),
		"Готовность к проверке: " + string(p.VerificationReadiness),
		"Окружение: " + string(p.EnvironmentStatus),
		"Готовность результата: " + string(p.ResultReadiness),
	}
	return lines
}

// formatRequestOutcomeText renders one RequestOutcome into a concise,
// terminal-safe owner view shared by `artelctl requests result --format text`
// and `artelctl notifications details --format text` for request_completed.
func formatRequestOutcomeText(outcome *domain.RequestOutcome) string {
	if outcome == nil || outcome.Result == nil {
		lines := []string{"Результат запроса ещё не записан."}
		if outcome != nil {
			lines = append(lines, formatOutcomeProgressLines(outcome.Progress)...)
			if outcome.Continuation != nil {
				lines = append(lines, "Продолжение запроса: "+sanitizeOutcomeInline(outcome.Continuation.ParentRequestID)+" (база "+sanitizeOutcomeInline(outcome.Continuation.PinnedBaseRevision)+")")
			}
		}
		if outcome != nil && outcome.Workspace != nil {
			if branch := sanitizeOutcomeInline(outcome.Workspace.Branch); branch != "" {
				lines = append(lines, "Ветка: "+branch)
			}
			if outcome.Workspace.State == "cleaned" {
				lines = append(lines, "Рабочая копия: очищена (локальная ветка сохранена)")
			} else if path := sanitizeOutcomeInline(outcome.Workspace.Path); path != "" {
				lines = append(lines, "Рабочая копия: "+path)
			}
		}
		return strings.Join(lines, "\n")
	}

	var sections []string
	rawSummary := outcome.Result.Summary
	if strings.TrimSpace(rawSummary) == "" {
		sections = append(sections, "Сохранённый итог для владельца отсутствует.")
		if verification := sanitizeOutcomeMultiline(outcome.Result.Verification); strings.TrimSpace(verification) != "" {
			sections = append(sections, "Проверка:\n"+verification)
		}
	} else {
		summary := sanitizeOutcomeMultiline(rawSummary)
		if strings.TrimSpace(summary) == "" {
			sections = append(sections, "Сохранённый итог не содержит печатного текста.")
			if verification := sanitizeOutcomeMultiline(outcome.Result.Verification); strings.TrimSpace(verification) != "" {
				sections = append(sections, "Проверка:\n"+verification)
			}
		} else {
			sections = append(sections, summary)
		}
	}

	var meta []string
	if rev := sanitizeOutcomeInline(outcome.Result.Revision); rev != "" {
		meta = append(meta, "Проверенная ревизия: "+rev)
	}
	if outcome.Workspace != nil {
		if branch := sanitizeOutcomeInline(outcome.Workspace.Branch); branch != "" {
			meta = append(meta, "Ветка: "+branch)
		}
		if outcome.Workspace.State == "cleaned" {
			meta = append(meta, "Рабочая копия: очищена (локальная ветка сохранена)")
		} else if path := sanitizeOutcomeInline(outcome.Workspace.Path); path != "" {
			meta = append(meta, "Рабочая копия: "+path)
		}
	}
	if outcome.Continuation != nil {
		meta = append(meta, "Продолжение запроса: "+sanitizeOutcomeInline(outcome.Continuation.ParentRequestID)+" (база "+sanitizeOutcomeInline(outcome.Continuation.PinnedBaseRevision)+")")
	}
	meta = append(meta, formatOutcomeProgressLines(outcome.Progress)...)
	meta = append(meta, localDeliveryNotice)
	sections = append(sections, strings.Join(meta, "\n"))

	return strings.Join(sections, "\n\n")
}
