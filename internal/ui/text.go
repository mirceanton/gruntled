package ui

import (
	"fmt"
	"iter"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// line is one line of a plan or an error. Tone picks its colour, and the sign in the text says the same.
type line struct{ Tone, Text string }

// code is a block of lines. Label says what it is to those who can't see where it stands.
type code struct {
	Label string
	Lines []line
}

var (
	// colours are the only terminal codes that are left out. Others can hide text: some even end only at another code, so
	// a terminal would ignore everything if that is missing.
	colours    = regexp.MustCompile(`\x1b\[[0-9;:]{0,30}m`)
	changeSign = regexp.MustCompile(`^\s*(-/\+|\+/-|\+|-|~)\s`)
	errorStart = regexp.MustCompile(`^[\s│╷]*Error: `)
)

// visible removes the colours that tools print, and shows everything else that could hide or reorder text as codes.
func visible(text string) string {
	text = strings.ReplaceAll(strings.ToValidUTF8(text, "\uFFFD"), "\r\n", "\n")
	text = colours.ReplaceAllString(text, "")
	if strings.IndexFunc(text, hidden) < 0 {
		return text
	}
	var shown strings.Builder
	shown.Grow(2 * len(text))
	for _, r := range text {
		if hidden(r) {
			fmt.Fprintf(&shown, "<U+%04X>", r)
		} else {
			shown.WriteRune(r)
		}
	}
	return shown.String()
}

// hidden matches characters that nobody can see, or that change the direction of text. Emoji in titles often end with a
// variation selector, and those two do no harm.
func hidden(r rune) bool {
	switch {
	case r == '\n' || r == '\t' || r == '\ufe0e' || r == '\ufe0f':
		return false
	case r < 0x7f:
		return r < ' '
	}
	const emptyBraille = '\u2800'
	return r == emptyBraille || unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp,
		unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// oneLine makes a name or a title safe to show in a sentence.
func oneLine(text string) string {
	return strings.Join(strings.FieldsFunc(visible(text), unicode.IsSpace), " ")
}

// linesOf goes through the lines of a text, without empty ones at its start and end.
func linesOf(text string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for l := range strings.SplitSeq(strings.Trim(text, "\r\n"), "\n") {
			if !yield(visible(strings.TrimSuffix(l, "\r"))) {
				return
			}
		}
	}
}

// lineHTML is about how much HTML and memory a line takes besides its text.
const lineHTML = 64

// fit returns as many lines of a text as fit into most bytes of HTML, how many bytes that is, and whether it is all.
func fit(text string, style func(string) line, most int) (lines []line, size int, whole bool) {
	whole = true
	if len(text) > most {
		// HTML is never shorter, apart from the colours. This saves working through text that can't fit.
		text, whole = text[:max(most, 0)], false
	}
	for text := range linesOf(text) {
		size += lineHTML
		for i, r := range text {
			if size > most {
				if i > 0 {
					lines = append(lines, style(text[:i]))
				}
				return lines, size, false
			}
			size += htmlSize(r)
		}
		if size > most {
			return lines, size, false
		}
		lines = append(lines, style(text))
	}
	return lines, size, whole
}

// fitEnd is like fit, but keeps the end of the text. It works through all of it, so the text itself must be small enough.
func fitEnd(text string, style func(string) line, most int) (lines []line, whole bool) {
	size := 0
	for _, text := range slices.Backward(slices.Collect(linesOf(text))) {
		size += lineHTML
		start := len(text)
		for start > 0 {
			r, length := utf8.DecodeLastRuneInString(text[:start])
			if size += htmlSize(r); size > most {
				break
			}
			start -= length
		}
		if size > most {
			if start < len(text) {
				lines = append(lines, style(text[start:]))
			}
			slices.Reverse(lines)
			return lines, false
		}
		lines = append(lines, style(text))
	}
	slices.Reverse(lines)
	return lines, true
}

// htmlSize returns how many bytes html/template writes for a character.
func htmlSize(r rune) int {
	switch r {
	case '<', '>':
		return len("&lt;")
	case '&', '+', '"', '\'':
		return len("&#43;")
	}
	return utf8.RuneLen(r)
}

func planLine(text string) line {
	if sign := changeSign.FindStringSubmatch(text); sign != nil {
		tone := map[string]string{"+": "create", "-": "destroy", "~": "update", "-/+": "replace", "+/-": "replace"}[sign[1]]
		return line{tone, text}
	}
	if strings.HasPrefix(strings.TrimSpace(text), "#") {
		return line{"about", text}
	}
	return blank(line{"", text})
}

func errorLine(text string) line {
	if errorStart.MatchString(text) {
		return line{"destroy", text}
	}
	return blank(line{"", text})
}

// blank keeps an empty line from collapsing.
func blank(l line) line {
	if l.Text == "" {
		l.Text = " "
	}
	return l
}

// resourceHeader has the wording of OpenTofu 1.13.2. It covers the whole line, because the keys in an address can contain
// anything.
var resourceHeader = regexp.MustCompile(`^  # (.+?) (will be created|will be destroyed|must be replaced|will be replaced, as requested|` +
	`will be replaced due to changes in replace_triggered_by|is tainted, so it must be replaced|will be updated in-place|will be removed from the OpenTofu state but will not be destroyed)$`)

// highlights shortens a plan to the addresses of its resources and the attributes that are updated or force a replacement.
// With risky, it leaves out resources that are only created or updated. It is a preview: the counts next to it come from
// the summary, never from here.
func highlights(plan string, risky bool) []line {
	var lines []line
	inside := ""
	for text := range linesOf(plan) {
		if found := resourceHeader.FindStringSubmatch(text); found != nil {
			switch found[2] {
			case "will be created":
				inside = "+"
			case "will be destroyed":
				inside = "-"
			case "will be updated in-place":
				inside = "~"
			case "will be removed from the OpenTofu state but will not be destroyed":
				inside = "."
			default:
				inside = "-/+"
			}
			if risky && (inside == "+" || inside == "~") {
				inside = ""
				continue
			}
			lines = append(lines, planLine(fmt.Sprintf("%3s %s", inside, found[1])))
			continue
		}
		if strings.HasPrefix(text, "  # (") {
			// The rest of a header.
			continue
		}
		if first, _ := utf8.DecodeRuneInString(text); strings.HasPrefix(text, "  # ") || unicode.IsLetter(first) {
			// Another kind of resource change, or something else, such as the outputs. What follows belongs to that.
			inside = ""
			continue
		}
		attribute := strings.HasPrefix(text, "      ") && !strings.HasPrefix(text, "       ") && changeSign.MatchString(text)
		if attribute && (inside == "~" || inside == "-/+" && strings.Contains(text, "# forces replacement")) {
			lines = append(lines, planLine("      "+strings.Join(strings.Fields(text), " ")))
		}
	}
	return lines
}

// moment is a time as the reader sees it. now is in the time zone to show.
type moment struct {
	time.Time
	now time.Time
}

func (m *moment) day() string {
	local := m.In(m.now.Location())
	date := func(t time.Time) string { return t.Format(time.DateOnly) }
	switch {
	case date(local) == date(m.now):
		return "Today"
	case date(local) == date(m.now.AddDate(0, 0, -1)):
		return "Yesterday"
	case local.Year() == m.now.Year():
		return local.Format("2 Jan")
	}
	return local.Format("2 Jan 2006")
}

func (m *moment) clock() string { return m.In(m.now.Location()).Format("15:04") }

// short is for lists, such as "Today 14:03".
func (m *moment) short() string { return m.day() + " " + m.clock() }

// sentence is for the end of a sentence, such as "today at 14:03".
func (m *moment) sentence() string {
	day := m.day()
	if day == "Today" || day == "Yesterday" {
		return strings.ToLower(day) + " at " + m.clock()
	}
	return "on " + day + " at " + m.clock()
}

// at is like sentence, but leaves out today, for where that is clear.
func (m *moment) at() string { return strings.TrimPrefix(m.sentence(), "today ") }

// ago says how long ago something was, such as "20 seconds ago".
func (m *moment) ago() string {
	passed := m.now.Sub(m.Time)
	switch {
	case passed < 2*time.Second:
		return "just now"
	case passed < 2*time.Minute:
		return fmt.Sprintf("%d seconds ago", int(passed.Seconds()))
	case passed < 2*time.Hour:
		return fmt.Sprintf("%d minutes ago", int(passed.Minutes()))
	case passed < 48*time.Hour:
		return fmt.Sprintf("%d hours ago", int(passed.Hours()))
	}
	return fmt.Sprintf("%d days ago", int(passed.Hours()/24))
}

func took(d time.Duration) string {
	d = max(d, 0).Truncate(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
}

// amount writes a number with its noun, such as "1 unit" or "2 units".
func amount(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// join writes a list as in a sentence: "a, b and c".
func join(parts []string) string {
	if len(parts) < 2 {
		return strings.Join(parts, "")
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// layout says how to group and shorten the units of one run. A unit belongs to its directory. If that directory lies next
// to other units, the unit belongs to the group of those and keeps the directory in its name, such as dhcp/guest.
type layout struct {
	groups, names map[string]string
}

func newLayout(units []string) layout {
	l := layout{make(map[string]string), make(map[string]string)}
	holdsUnits, leaves := make(map[string]bool), make(map[string]int)
	for _, unit := range units {
		holdsUnits[path.Dir(unit)] = true
	}
	for _, unit := range units {
		group := path.Dir(unit)
		for group != "." && group != "/" && holdsUnits[path.Dir(group)] {
			group = path.Dir(group)
		}
		l.groups[unit] = group
		l.names[unit] = strings.TrimPrefix(unit, group+"/")
		leaves[l.names[unit]]++
	}
	for _, unit := range units {
		if leaves[l.names[unit]] > 1 {
			l.names[unit] = unit
		}
	}
	return l
}

// name returns a unit's short name.
func (l layout) name(unit string) string {
	if name := l.names[unit]; name != "" {
		return oneLine(name)
	}
	return oneLine(unit)
}
