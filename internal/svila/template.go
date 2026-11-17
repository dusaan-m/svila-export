package svila

import (
	"fmt"
	"strings"
	"time"
	"unicode"
)

const DefaultTitleTemplate = "padel {dd}.{mm}.{yyyy}"

const emptyPlaceholder = '\x00'

type TitleData struct {
	MatchDate string
	StartTime *time.Time
	Club      string
	Court     string
	Location  *time.Location
}

func RenderTitleFromMetadata(tmpl, matchDate string, meta MatchMetadata, loc *time.Location) string {
	startTime := meta.StartTime
	if startTime == nil {
		startTime = meta.CreatedAt
	}
	return RenderTitle(tmpl, TitleData{
		MatchDate: matchDate,
		StartTime: startTime,
		Club:      meta.ClubName,
		Court:     meta.CourtDisplay(),
		Location:  loc,
	})
}

func RenderTitle(tmpl string, data TitleData) string {
	rawTemplate := strings.TrimSpace(tmpl)
	if rawTemplate == "" {
		rawTemplate = DefaultTitleTemplate
	}

	var dd, mm, yyyy string
	hasValidDate := false
	if parsedDate, err := time.Parse("2006-01-02", strings.TrimSpace(data.MatchDate)); err == nil {
		dd = parsedDate.Format("02")
		mm = parsedDate.Format("01")
		yyyy = parsedDate.Format("2006")
		hasValidDate = true
	}

	var hh, minStr string
	if data.StartTime != nil {
		loc := data.Location
		if loc == nil {
			loc = time.Local
		}
		localTime := data.StartTime.In(loc)
		hh = localTime.Format("15")
		minStr = localTime.Format("04")
	}

	club := sanitizeTitleValue(data.Club)
	court := sanitizeTitleValue(data.Court)

	replacer := strings.NewReplacer(
		"{dd}", orMissingSentinel(dd),
		"{mm}", orMissingSentinel(mm),
		"{yyyy}", orMissingSentinel(yyyy),
		"{HH}", orMissingSentinel(hh),
		"{MM}", orMissingSentinel(minStr),
		"{club}", orMissingSentinel(club),
		"{court}", orMissingSentinel(court),
	)
	rendered := replacer.Replace(rawTemplate)
	cleaned := cleanMissingPlaceholders(rendered)
	if cleaned != "" {
		return cleaned
	}
	if hasValidDate {
		return fmt.Sprintf("padel %s.%s.%s", dd, mm, yyyy)
	}
	return "Padel match"
}

func sanitizeTitleValue(s string) string {
	s = strings.ReplaceAll(s, string(emptyPlaceholder), "")
	return strings.Join(strings.Fields(s), " ")
}

func orMissingSentinel(v string) string {
	if v == "" {
		return string(emptyPlaceholder)
	}
	return v
}

func isSeparatorRune(r rune) bool {
	switch r {
	case '-', '–', '—', '|', '/', '·', '•', ',', ':', ';', '@':
		return true
	default:
		return false
	}
}

func cleanMissingPlaceholders(input string) string {
	if !strings.ContainsRune(input, emptyPlaceholder) {
		return strings.Join(strings.Fields(input), " ")
	}

	runes := []rune(input)
	for {
		before := string(runes)
		runes = collapseAdjacentSentinels(runes)
		runes = collapseEmptyBrackets(runes)
		runes = stripBoundarySentinels(runes)
		runes = collapseFlankedOrDanglingSeparators(runes)
		if string(runes) == before {
			break
		}
	}

	var final []rune
	for _, r := range runes {
		if r != emptyPlaceholder {
			final = append(final, r)
		}
	}
	return strings.Join(strings.Fields(string(final)), " ")
}

func collapseAdjacentSentinels(runes []rune) []rune {
	out := make([]rune, 0, len(runes))
	for i := 0; i < len(runes); i++ {
		if runes[i] != emptyPlaceholder {
			out = append(out, runes[i])
			continue
		}
		j := i + 1
		for {
			// Collapse date/numeric dot directly between two empty placeholders (e.g. "{dd}.{mm}.{yyyy}").
			if j+1 < len(runes) && runes[j] == '.' && runes[j+1] == emptyPlaceholder {
				j += 2
				continue
			}
			k := j
			for k < len(runes) && (unicode.IsSpace(runes[k]) || isSeparatorRune(runes[k])) {
				k++
			}
			if k < len(runes) && runes[k] == emptyPlaceholder {
				j = k + 1
				continue
			}
			break
		}
		out = append(out, emptyPlaceholder)
		i = j - 1
	}
	return out
}

func collapseEmptyBrackets(runes []rune) []rune {
	out := make([]rune, 0, len(runes))
	for i := 0; i < len(runes); i++ {
		open := runes[i]
		if open != '(' && open != '[' {
			out = append(out, open)
			continue
		}
		closeCh := ')'
		if open == '[' {
			closeCh = ']'
		}
		j := i + 1
		for j < len(runes) && runes[j] != closeCh {
			if runes[j] == '(' || runes[j] == '[' {
				j = len(runes)
				break
			}
			j++
		}
		if j >= len(runes) {
			out = append(out, open)
			continue
		}
		inner := runes[i+1 : j]
		if !containsSentinel(inner) {
			out = append(out, runes[i:j+1]...)
			i = j
			continue
		}
		cleanedInner := cleanBracketInner(inner)
		if len(cleanedInner) == 0 || allSentinelOrSpaceOrSep(cleanedInner) {
			out = append(out, emptyPlaceholder)
		} else {
			out = append(out, open)
			out = append(out, cleanedInner...)
			out = append(out, closeCh)
		}
		i = j
	}
	return out
}

func containsSentinel(runes []rune) bool {
	for _, r := range runes {
		if r == emptyPlaceholder {
			return true
		}
	}
	return false
}

func allSentinelOrSpaceOrSep(runes []rune) bool {
	for _, r := range runes {
		if r != emptyPlaceholder && !unicode.IsSpace(r) && !isSeparatorRune(r) {
			return false
		}
	}
	return true
}

func cleanBracketInner(inner []rune) []rune {
	start := 0
	for start < len(inner) && (unicode.IsSpace(inner[start]) || inner[start] == emptyPlaceholder || isSeparatorRune(inner[start])) {
		start++
	}
	end := len(inner)
	for end > start && (unicode.IsSpace(inner[end-1]) || inner[end-1] == emptyPlaceholder || isSeparatorRune(inner[end-1])) {
		end--
	}
	return inner[start:end]
}

func stripBoundarySentinels(runes []rune) []rune {
	start := 0
	for start < len(runes) && unicode.IsSpace(runes[start]) {
		start++
	}
	if start < len(runes) && runes[start] == emptyPlaceholder {
		k := start + 1
		for k < len(runes) && (unicode.IsSpace(runes[k]) || isSeparatorRune(runes[k])) {
			k++
		}
		runes = runes[k:]
	}

	end := len(runes)
	for end > 0 && unicode.IsSpace(runes[end-1]) {
		end--
	}
	if end > 0 && runes[end-1] == emptyPlaceholder {
		k := end - 1
		for k > 0 && (unicode.IsSpace(runes[k-1]) || isSeparatorRune(runes[k-1])) {
			k--
		}
		runes = runes[:k]
	}
	return runes
}

func collapseFlankedOrDanglingSeparators(runes []rune) []rune {
	for i := 0; i < len(runes); i++ {
		if runes[i] != emptyPlaceholder {
			continue
		}

		leftStart := i
		hasLeftSep := false
		for leftStart > 0 && unicode.IsSpace(runes[leftStart-1]) {
			leftStart--
		}
		if leftStart > 0 && isSeparatorRune(runes[leftStart-1]) {
			hasLeftSep = true
			for leftStart > 0 && (isSeparatorRune(runes[leftStart-1]) || unicode.IsSpace(runes[leftStart-1])) {
				leftStart--
			}
		}

		rightEnd := i + 1
		hasRightSep := false
		firstRightSepIdx := -1
		for rightEnd < len(runes) && unicode.IsSpace(runes[rightEnd]) {
			rightEnd++
		}
		if rightEnd < len(runes) && isSeparatorRune(runes[rightEnd]) {
			hasRightSep = true
			firstRightSepIdx = rightEnd
			for rightEnd < len(runes) && (isSeparatorRune(runes[rightEnd]) || unicode.IsSpace(runes[rightEnd])) {
				rightEnd++
			}
		}

		var replacement []rune
		if hasLeftSep && hasRightSep {
			// Keep one separator (the right-hand one) between surviving tokens.
			replacement = []rune{' ', runes[firstRightSepIdx], ' '}
		} else if leftStart > 0 && rightEnd < len(runes) {
			replacement = []rune{' '}
		}

		updated := make([]rune, 0, leftStart+len(replacement)+(len(runes)-rightEnd))
		updated = append(updated, runes[:leftStart]...)
		updated = append(updated, replacement...)
		updated = append(updated, runes[rightEnd:]...)
		return updated
	}
	return runes
}
