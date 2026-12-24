package main

import (
	"regexp"
	"strings"
)

const (
	// maxMessageLength is the most characters of a turn's text in one message.
	maxMessageLength = 3500

	// Slack allows 3000 characters in the text of a section.
	maxDescriptionLength = 2500
	maxPreviewLength     = 2500

	// tabStop is the distance between the columns that a tab in Markdown goes to.
	tabStop = 4
	// maxIndent is the most columns by which the start of a block can be indented.
	maxIndent = 3
)

var (
	// Slack escapes these three characters in the text of a message, and asks
	// for the same in a text it gets.
	escapeMrkdwn   = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	unescapeMrkdwn = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">").Replace

	// plainPreview puts similar characters in place of those that end a code
	// block or start and end a link or a mention.
	plainPreview = strings.NewReplacer("`", "ˋ", "<", "‹", ">", "›").Replace

	// Each matches the rest of a line behind its indentation.
	fencePattern     = regexp.MustCompile("^(`{3,}|~{3,})(.*)$")
	headingPattern   = regexp.MustCompile(`^#{1,6}(?:[ \t]+(.*?)(?:[ \t]+#+)?)?[ \t]*$`)
	underlinePattern = regexp.MustCompile(`^(?:=+|-+)[ \t]*$`)
	breakPattern     = regexp.MustCompile(`^(?:(?:\*[ \t]*){3,}|(?:-[ \t]*){3,}|(?:_[ \t]*){3,})$`)
	itemPattern      = regexp.MustCompile(`^(?:[-+*]|([0-9]{1,9})[.)])(?:[ \t]|$)`)
	delimiterPattern = regexp.MustCompile(`^\|?[ \t]*:?-+:?[ \t]*(?:\|[ \t]*:?-+:?[ \t]*)*\|?[ \t]*$`)

	// htmlBlocks are the kinds of HTML block: what its first line starts with, and
	// what its last line holds, which can be the first one.
	htmlBlocks = []struct{ start, end *regexp.Regexp }{
		{regexp.MustCompile(`(?i)^<(?:script|pre|textarea|style)(?:[ \t>]|$)`), regexp.MustCompile(`(?i)</(?:script|pre|textarea|style)>`)},
		{regexp.MustCompile(`^<!--`), regexp.MustCompile(`-->`)},
		{regexp.MustCompile(`^<\?`), regexp.MustCompile(`\?>`)},
		{regexp.MustCompile(`^<![A-Z]`), regexp.MustCompile(`>`)},
		{regexp.MustCompile(`(?i)^<!\[CDATA\[`), regexp.MustCompile(`\]\]>`)},
		{regexp.MustCompile(`(?i)^</?(?:address|article|aside|base|basefont|blockquote|body|caption|center|col|colgroup|dd|details|dialog|dir|` +
			`div|dl|dt|fieldset|figcaption|figure|footer|form|frame|frameset|h[1-6]|head|header|hr|html|iframe|legend|li|link|main|menu|` +
			`menuitem|nav|noframes|ol|optgroup|option|p|param|section|source|summary|table|tbody|td|tfoot|th|thead|title|tr|track|ul)` +
			`(?:[ \t]|/?>|$)`), blankPattern},
	}
	// tagPattern matches a line that is one tag. It starts an HTML block too, which a
	// blank line ends, but not within a paragraph.
	tagPattern = regexp.MustCompile(`^<(?:[A-Za-z][A-Za-z0-9-]*(?:[ \t]+[A-Za-z_:][\w:.-]*(?:[ \t]*=[ \t]*(?:[^ \t"'=<>` + "`" +
		`]+|'[^']*'|"[^"]*"))?)*[ \t]*/?|/[A-Za-z][A-Za-z0-9-]*[ \t]*)>[ \t]*$`)
	blankPattern = regexp.MustCompile(`^[ \t]*$`)
)

// toMrkdwn converts GitHub-flavoured Markdown to Slack's mrkdwn. A fenced code
// block and a code span stay as written, but for the quote markers of their lines.
func toMrkdwn(markdown string) string {
	var c converter
	for _, line := range strings.Split(markdown, "\n") {
		c.add(line)
	}
	c.endParagraph(false)
	return strings.Join(c.converted, "\n")
}

// converter converts Markdown line by line, and holds a paragraph until its end,
// since a code span, a link and a bold text can each go on over its lines.
type converter struct {
	converted  []string
	containers []container     // the quotes and list items that are open, outermost first
	fence      string          // the characters that opened the fenced code block; empty outside one
	html       *regexp.Regexp  // what the line that ends the HTML block holds; nil outside one
	paragraph  []paragraphLine // empty outside one
	table      bool            // the paragraph is a table, whose cells are texts of their own
}

// container is a quote, or a list item, whose content is indented by width.
type container struct {
	quote bool
	width int
	empty bool // the item has only its marker so far, so a blank line ends it
}

type paragraphLine struct {
	prefix string // converted
	text   string
	end    string // a carriage return, or empty
}

// cursor is a place in a line, with the column that a tab counts towards.
type cursor struct {
	line   string
	at     int
	column int
	spare  int // columns of the tab before at that count as still ahead
}

func (c *cursor) rest() string { return c.line[c.at:] }

func (c *cursor) isBlank() bool { return strings.TrimLeft(c.rest(), " \t") == "" }

// indent returns how many columns of white space are ahead.
func (c *cursor) indent() int {
	ahead := *c
	for ahead.at < len(ahead.line) && strings.IndexByte(" \t", ahead.line[ahead.at]) >= 0 {
		ahead.pass()
	}
	return c.spare + ahead.column - c.column
}

// pass moves behind the next character.
func (c *cursor) pass() {
	if c.line[c.at] == '\t' {
		c.column += tabStop - c.column%tabStop
	} else {
		c.column++
	}
	c.at++
}

// skip moves over white space of that many columns, or to its end.
func (c *cursor) skip(columns int) {
	for {
		used := min(columns, c.spare)
		c.spare, columns = c.spare-used, columns-used
		if columns == 0 || c.at == len(c.line) || strings.IndexByte(" \t", c.line[c.at]) < 0 {
			return
		}
		before := c.column
		c.pass()
		c.spare = c.column - before
	}
}

// skipQuote moves behind the marker of a quote, if one is next.
func (c *cursor) skipQuote() bool {
	after := *c
	if after.indent() > maxIndent {
		return false
	}
	after.skip(maxIndent)
	if !strings.HasPrefix(after.rest(), ">") {
		return false
	}
	after.pass()
	after.skip(1)
	*c = after
	return true
}

// enter moves over what the open containers have on a line, and returns how many
// of them the line is in.
func (c *converter) enter(at *cursor) int {
	for n, in := range c.containers {
		switch {
		case in.quote:
			if !at.skipQuote() {
				return n
			}
		case at.isBlank():
			if in.empty {
				return n
			}
		case at.indent() < in.width:
			return n
		default:
			at.skip(in.width)
		}
	}
	return len(c.containers)
}

// add takes the next line.
func (c *converter) add(line string) {
	text, returned := strings.CutSuffix(line, "\r")
	at := cursor{line: text}
	entered := c.enter(&at)
	prefix := escapeMrkdwn(text[:at.at])
	switch {
	case entered < len(c.containers):
		c.fence, c.html = "", nil // The end of a container ends the block in it.
	case c.fence != "":
		if c.endsFence(at) {
			c.fence = ""
		}
		c.converted = append(c.converted, prefix+line[at.at:])
		return
	case c.html != nil:
		c.addHTML(prefix, at.rest(), c.html)
		return
	}
	if !at.isBlank() {
		for i := range entered {
			c.containers[i].empty = false
		}
	}
	continues := entered == len(c.containers) && len(c.paragraph) > 0
	// leave ends the blocks that the line is not in.
	leave := func(heading bool) {
		c.endParagraph(heading)
		c.containers = c.containers[:entered]
	}

	for !at.isBlank() {
		start := at
		if at.skipQuote() {
			leave(false)
			c.containers, entered, continues = append(c.containers, container{quote: true}), entered+1, false
			prefix += escapeMrkdwn(text[start.at:at.at])
			continue
		}
		indent := at.indent()
		if indent > maxIndent {
			break
		}
		at.skip(indent)
		rest := at.rest()
		inParagraph := continues && !c.table
		if fence := fencePattern.FindStringSubmatch(rest); fence != nil && (fence[1][0] == '~' || !strings.Contains(fence[2], "`")) {
			leave(false)
			c.fence = fence[1]
			c.converted = append(c.converted, prefix+line[start.at:])
			return
		}
		if end := htmlEnd(rest, inParagraph); end != nil {
			leave(false)
			c.addHTML(prefix, text[start.at:], end)
			return
		}
		if inParagraph && underlinePattern.MatchString(rest) {
			leave(true)
			return
		}
		if heading := headingPattern.FindStringSubmatch(rest); heading != nil {
			leave(false)
			if heading[1] == "" {
				c.converted = append(c.converted, prefix+text[start.at:])
			} else {
				c.converted = append(c.converted, prefix+boldLines(convertInline(heading[1], true)))
			}
			return
		}
		if breakPattern.MatchString(rest) {
			leave(false)
			c.converted = append(c.converted, prefix+text[start.at:])
			return
		}
		marker := itemPattern.FindStringSubmatch(rest)
		if marker == nil {
			at = start
			break
		}
		width := len(strings.TrimRight(marker[0], " \t"))
		content := at
		for range width {
			content.pass()
		}
		// Neither an empty item nor a number other than 1 ends a paragraph.
		if inParagraph && (content.isBlank() || marker[1] != "" && strings.TrimLeft(marker[1], "0") != "1") {
			at = start
			break
		}
		space := content.indent()
		if content.isBlank() || space > tabStop {
			space = 1
		}
		content.skip(space)
		leave(false)
		c.containers = append(c.containers, container{width: indent + width + space, empty: content.isBlank()})
		entered, continues = entered+1, false
		bullet := rest[:width]
		if bullet == "-" || bullet == "*" {
			bullet = "•"
		}
		prefix += text[start.at:at.at] + bullet + text[at.at+width:content.at]
		at = content
	}

	switch {
	case at.isBlank():
		leave(false)
		c.converted = append(c.converted, prefix+at.rest())
		return
	case len(c.paragraph) == 0 || c.table && (!continues || at.indent() > maxIndent):
		leave(false)
		if at.indent() > maxIndent { // A line of an indented code block is no part of a paragraph.
			c.converted = append(c.converted, prefix+convertInline(at.rest(), false))
			return
		}
	case continues && !c.table && at.indent() <= maxIndent && c.startsTable(at.rest()):
		header := len(c.paragraph) - 1
		row := c.paragraph[header]
		c.paragraph = c.paragraph[:header]
		c.endParagraph(false)
		c.paragraph, c.table = []paragraphLine{row}, true
	}
	end := ""
	if returned {
		end = "\r"
	}
	// A line that lacks the markers of the paragraph's containers goes on with it.
	c.paragraph = append(c.paragraph, paragraphLine{prefix, at.rest(), end})
}

// endsFence reports whether the rest of a line ends the fenced code block: at
// least as many of the characters that opened it, alone and not indented too far.
func (c *converter) endsFence(at cursor) bool {
	if at.indent() > maxIndent {
		return false
	}
	fence := fencePattern.FindStringSubmatch(strings.TrimLeft(at.rest(), " \t"))
	return fence != nil && strings.HasPrefix(fence[1], c.fence) && blankPattern.MatchString(fence[2])
}

// htmlEnd returns what the last line of the HTML block that a line starts holds, or
// nil when the line starts none. No fence and no other block starts within such a
// block.
func htmlEnd(line string, inParagraph bool) *regexp.Regexp {
	for _, kind := range htmlBlocks {
		if kind.start.MatchString(line) {
			return kind.end
		}
	}
	if !inParagraph && tagPattern.MatchString(line) {
		return blankPattern
	}
	return nil
}

// addHTML converts a line of an HTML block, which ends with a line that end matches.
func (c *converter) addHTML(prefix, line string, end *regexp.Regexp) {
	c.html = end
	if end.MatchString(line) {
		c.html = nil
	}
	c.converted = append(c.converted, prefix+convertInline(line, false))
}

// startsTable reports whether a line makes the paragraph's last line the header of
// a table.
func (c *converter) startsTable(line string) bool {
	line = strings.TrimLeft(line, " \t")
	return strings.ContainsAny(line, "|:") && delimiterPattern.MatchString(line) &&
		len(tableCells(line)) == len(tableCells(c.paragraph[len(c.paragraph)-1].text))
}

// endParagraph converts the paragraph, if there is one, as a heading or as plain
// text.
func (c *converter) endParagraph(heading bool) {
	lines := c.paragraph
	if len(lines) == 0 {
		return
	}
	if c.table {
		for _, row := range lines {
			var cells []string
			for _, cell := range splitCells(row.text) {
				cells = append(cells, convertInline(cell, false))
			}
			c.converted = append(c.converted, row.prefix+strings.Join(cells, "|"))
		}
	} else {
		texts := make([]string, len(lines))
		for i, line := range lines {
			texts[i] = line.text
		}
		text := convertInline(strings.Join(texts, "\n"), heading)
		if heading {
			text = boldLines(text)
		}
		c.converted = append(c.converted, withPrefixes(text, lines))
	}
	c.paragraph, c.table = nil, false
}

// withPrefixes puts the prefix of each line of a paragraph into its converted text.
func withPrefixes(text string, lines []paragraphLine) string {
	var whole strings.Builder
	whole.WriteString(lines[0].prefix)
	line := 0
	for _, char := range text {
		switch string(char) {
		case "\n":
			line++
			whole.WriteString("\n" + lines[line].prefix)
		case codeBreak:
			line++
			whole.WriteString(lines[line-1].end + "\n" + lines[line].prefix)
		case joinedBreak:
			line++
		default:
			whole.WriteRune(char)
		}
	}
	return whole.String()
}

// splitCells splits a table's row at each | that no backslash escapes.
func splitCells(row string) []string {
	var cells []string
	start := 0
	for at := 0; at < len(row); at++ {
		switch row[at] {
		case '\\':
			at++
		case '|':
			cells = append(cells, row[start:at])
			start = at + 1
		}
	}
	return append(cells, row[start:])
}

// tableCells returns the cells of a table's row without what is outside a | at its
// start and one at its end.
func tableCells(row string) []string {
	cells := splitCells(strings.TrimSpace(row))
	if len(cells) > 1 && cells[0] == "" {
		cells = cells[1:]
	}
	if len(cells) > 1 && cells[len(cells)-1] == "" {
		cells = cells[:len(cells)-1]
	}
	return cells
}

// splitMessage splits a text into messages of at most maxMessageLength
// characters, between lines where it can.
func splitMessage(text string) []string {
	var messages []string
	message := ""
	length := 0
	flush := func() {
		if strings.TrimSpace(message) != "" { // Slack refuses a message without a text.
			messages = append(messages, message)
		}
		message, length = "", 0
	}
	for i, line := range strings.Split(text, "\n") {
		runes := []rune(line)
		if i > 0 && length+1+len(runes) <= maxMessageLength {
			message += "\n" + line
			length += 1 + len(runes)
			continue
		}
		if i > 0 {
			flush()
		}
		for len(runes) > maxMessageLength {
			message = string(runes[:maxMessageLength])
			flush()
			runes = runes[maxMessageLength:]
		}
		message, length = string(runes), len(runes)
	}
	flush()
	return messages
}

// clip returns the first characters of a text, at most limit.
func clip(text string, limit int) string {
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit])
	}
	return text
}
