package ui

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// line is one line of a plan or an error. Tone picks its colour, and the sign in the text says the same.
type line struct{ Tone, Text string }

var (
	terminalCodes = regexp.MustCompile(`\x1b(\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)?)`)
	changeSign    = regexp.MustCompile(`^\s*(-/\+|\+/-|\+|-|~)\s`)
	errorStart    = regexp.MustCompile(`^[\s│╷]*Error: `)
)

// visible removes the colours that tools print, and shows characters that could hide or reorder text as codes.
func visible(text string) string {
	text = strings.ReplaceAll(strings.ToValidUTF8(text, "\uFFFD"), "\r", "")
	return hidden.ReplaceAllStringFunc(terminalCodes.ReplaceAllString(text, ""), func(found string) string {
		return fmt.Sprintf("<U+%04X>", []rune(found)[0])
	})
}

// hidden matches control characters other than line ends and tabs, and characters that change the direction of text or
// have no width.
var hidden = regexp.MustCompile(`[\x00-\x08\x0b\x0c\x0e-\x1f\x7f-\x{9f}\x{ad}\x{61c}\x{200b}\x{200e}\x{200f}\x{202a}-\x{202e}\x{2060}-\x{2069}\x{feff}]`)

// oneLine makes a name or a title safe to show in a sentence.
func oneLine(text string) string {
	return strings.Join(strings.FieldsFunc(visible(text), unicode.IsSpace), " ")
}

func splitLines(text string) []string {
	return strings.Split(strings.Trim(visible(text), "\n"), "\n")
}

func planLines(text string) []line {
	var lines []line
	for _, text := range splitLines(text) {
		lines = append(lines, planLine(text))
	}
	return lines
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

func errorLines(text string) []line {
	var lines []line
	for _, text := range splitLines(text) {
		tone := ""
		if errorStart.MatchString(text) {
			tone = "destroy"
		}
		lines = append(lines, blank(line{tone, text}))
	}
	return lines
}

// blank keeps an empty line from collapsing.
func blank(l line) line {
	if l.Text == "" {
		l.Text = " "
	}
	return l
}

var resourceHeader = regexp.MustCompile(`^  # (.+?) (will be created|will be destroyed|must be replaced|will be replaced|is tainted, so must be replaced|will be updated in-place|will no longer be managed)\b`)

// highlights shortens a plan to the addresses of its resources and the attributes that are updated or force a replacement.
// With risky, it leaves out resources that are only created or updated. It is a preview: the counts next to it come from
// the summary, never from here.
func highlights(plan string, risky bool) []line {
	var lines []line
	inside := ""
	for _, text := range splitLines(plan) {
		if found := resourceHeader.FindStringSubmatch(text); found != nil {
			switch found[2] {
			case "will be created":
				inside = "+"
			case "will be destroyed":
				inside = "-"
			case "will be updated in-place":
				inside = "~"
			case "will no longer be managed":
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
		if strings.HasPrefix(text, "  # ") {
			// Another kind of resource change, or the rest of a header.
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
