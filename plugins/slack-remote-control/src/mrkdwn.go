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
)

var (
	// Slack escapes these three characters in the text of a message, and asks
	// for the same in a text it gets.
	escapeMrkdwn   = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	unescapeMrkdwn = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">").Replace

	// plainPreview puts similar characters in place of those that end a code
	// block or start and end a link or a mention.
	plainPreview = strings.NewReplacer("`", "ˋ", "<", "‹", ">", "›").Replace

	// In a list a fence can be indented by any width.
	fencePattern = regexp.MustCompile("^[ \t]*(`{3,}|~{3,})(.*)$")
	// Lists and quotes can hold each other, so a line can have several markers.
	markersPattern = regexp.MustCompile(`^(?:[ \t]*(?:[-*+]|[0-9]{1,9}[.)])[ \t]+|[ \t]*>[ \t]?)*`)
	quotePattern   = regexp.MustCompile(`^[ \t]*>[ \t]?`)
	headingPattern = regexp.MustCompile(`^ {0,3}#{1,6}[ \t]+(.*?)(?:[ \t]+#+)?[ \t]*$`)
	bulletPattern  = regexp.MustCompile(`^([ \t]*)[-*]([ \t]+)`)
	linkPattern    = regexp.MustCompile(`^\[((?:[^\[\]]|\[[^\[\]]*\])*)\]\(((?:[^\s()]|\([^\s()]*\))+)(?:\s+"[^"]*")?\)`)
)

// toMrkdwn converts GitHub-flavoured Markdown to Slack's mrkdwn, line by line. It
// converts nothing of a fenced code block but the list markers before its start and
// the quote markers of its lines.
func toMrkdwn(markdown string) string {
	lines := strings.Split(markdown, "\n")
	fence := ""
	quotes := 0 // how many quotes the fenced code block is in
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if fence != "" {
			if markers, quoted := quoteMarkers(line, quotes); quoted {
				// A fence ends with at least as many of the same characters alone.
				match := fencePattern.FindStringSubmatch(line[len(markers):])
				if match != nil && strings.HasPrefix(match[1], fence) && strings.TrimSpace(match[2]) == "" {
					fence = ""
				}
				lines[i] = escapeMrkdwn(markers) + lines[i][len(markers):]
				continue
			}
			fence = "" // The end of a quote ends the code block in it.
		}
		markers := markersPattern.FindString(line)
		match := fencePattern.FindStringSubmatch(line[len(markers):])
		if match != nil && (match[1][0] == '~' || !strings.Contains(match[2], "`")) {
			fence, quotes = match[1], strings.Count(markers, ">")
			lines[i] = lineToMrkdwn(markers) + lines[i][len(markers):]
		} else {
			lines[i] = lineToMrkdwn(line)
		}
	}
	return strings.Join(lines, "\n")
}

// quoteMarkers returns the first markers of quotes that line starts with, as many
// as count, or false when it starts with fewer.
func quoteMarkers(line string, count int) (string, bool) {
	length := 0
	for range count {
		marker := quotePattern.FindString(line[length:])
		if marker == "" {
			return "", false
		}
		length += len(marker)
	}
	return line[:length], true
}

func lineToMrkdwn(line string) string {
	if heading := headingPattern.FindStringSubmatch(line); heading != nil && heading[1] != "" {
		return "*" + inlineToMrkdwn(heading[1], true) + "*"
	}
	if bullet := bulletPattern.FindStringSubmatch(line); bullet != nil {
		return bullet[1] + "•" + bullet[2] + inlineToMrkdwn(line[len(bullet[0]):], false)
	}
	return inlineToMrkdwn(line, false)
}

// inlineToMrkdwn converts the text of one line. In a text that is bold as a
// whole, bold parts lose their marks, since mrkdwn does not nest them.
func inlineToMrkdwn(text string, bold bool) string {
	var converted strings.Builder
	for text != "" {
		if code := codeSpan(text); code != "" {
			converted.WriteString(code)
			text = text[len(code):]
			continue
		}
		if link := linkParts(text); link != nil {
			label := escapeMrkdwn(withoutBoldMarks(link[1]))
			converted.WriteString("<" + escapeMrkdwn(link[2]) + "|" + label + ">")
			text = text[len(link[0]):]
			continue
		}
		if strong := boldText(text); strong != "" {
			inner := inlineToMrkdwn(strong, true)
			if !bold {
				inner = "*" + inner + "*"
			}
			converted.WriteString(inner)
			text = text[len("**"+strong+"**"):]
			continue
		}
		// Every construct starts with one of these characters.
		plain := 1 + strings.IndexAny(text[1:], "`[*")
		switch {
		case text[0] == '`':
			plain = len(text) - len(strings.TrimLeft(text, "`"))
		case plain == 0:
			plain = len(text)
		}
		converted.WriteString(escapeMrkdwn(text[:plain]))
		text = text[plain:]
	}
	return converted.String()
}

// linkParts returns the link that text starts with, its label and its URL, or nil
// when there is none. A code span that starts in a label and ends after it leaves
// no link.
func linkParts(text string) []string {
	link := linkPattern.FindStringSubmatch(text)
	if link == nil {
		return nil
	}
	end := 1 + len(link[1])
	at := 1
	for at < end {
		at += stepLength(text[at:])
	}
	if at > end {
		return nil
	}
	return link
}

// withoutBoldMarks returns text without each ** outside its code spans.
func withoutBoldMarks(text string) string {
	var plain strings.Builder
	for text != "" {
		if rest, marked := strings.CutPrefix(text, "**"); marked {
			text = rest
			continue
		}
		length := stepLength(text)
		plain.WriteString(text[:length])
		text = text[length:]
	}
	return plain.String()
}

// stepLength returns the length of what a search for code spans passes over at the
// start of text: a code span, all backticks there that start none, or one byte.
func stepLength(text string) int {
	if code := codeSpan(text); code != "" {
		return len(code)
	}
	return max(1, len(text)-len(strings.TrimLeft(text, "`")))
}

// boldText returns the bold text between the ** that text starts with and the **
// that ends it, or an empty text when there is none.
func boldText(text string) string {
	if !strings.HasPrefix(text, "**") || len(text) == 2 || strings.ContainsRune(" \t*", rune(text[2])) {
		return ""
	}
	for at := 2; at < len(text); {
		switch code := codeSpan(text[at:]); {
		case code != "":
			at += len(code)
		case text[at] == '`':
			at += len(text[at:]) - len(strings.TrimLeft(text[at:], "`"))
		case strings.HasPrefix(text[at:], "**") && text[at-1] != ' ' && text[at-1] != '\t':
			return text[2:at]
		default:
			at++
		}
	}
	return ""
}

// codeSpan returns the code span that text starts with, its backticks included,
// or an empty text.
func codeSpan(text string) string {
	ticks := len(text) - len(strings.TrimLeft(text, "`"))
	if ticks == 0 {
		return ""
	}
	for at := ticks; at < len(text); {
		start := strings.IndexByte(text[at:], '`')
		if start < 0 {
			return ""
		}
		at += start
		run := len(text[at:]) - len(strings.TrimLeft(text[at:], "`"))
		at += run
		if run == ticks {
			return text[:at]
		}
	}
	return ""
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
