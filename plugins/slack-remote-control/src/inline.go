package main

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// convertInline marks a line break that is not a plain one with these characters.
const (
	codeBreak   = "\x01" // within a code span
	joinedBreak = "\x02" // left out, since a link goes on over it
)

const asciiPunctuation = "!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~"

var (
	withoutMarks = strings.NewReplacer(codeBreak, "\uFFFD", joinedBreak, "\uFFFD").Replace
	breakInLabel = regexp.MustCompile(`[ \t]*\n[ \t]*`)
	escapedMark  = regexp.MustCompile("\\\\([!-/:-@\\[-`{-~])")
)

// inlineText is a text with the places of its constructs, each by its start.
type inlineText struct {
	text    string
	spans   map[int]int // code spans: their ends
	links   map[int]inlineLink
	strongs map[int]int  // the ** that start bold texts: the ** that end them
	italics map[int]bool // the single * of each pair that has one in a longer run
}

type inlineLink struct {
	label int // the end of its label
	end   int
	url   string
}

// convertInline converts a text without blocks. In a text that is bold as a whole,
// bold parts lose their marks, since mrkdwn does not nest them.
func convertInline(text string, bold bool) string {
	t := parseInline(withoutMarks(text))
	return t.convert(0, len(t.text), bold, false)
}

// bracket is a [ that may start a link's label.
type bracket struct {
	at    int
	stars int // how many runs of stars came before it
	image bool
	dead  bool // a link in its label leaves it none
}

// parseInline finds the constructs as GitHub does: a code span goes before a link,
// and a link before a bold text.
func parseInline(text string) *inlineText {
	t := &inlineText{text: text, spans: map[int]int{}, links: map[int]inlineLink{}, strongs: map[int]int{}, italics: map[int]bool{}}
	var brackets []bracket
	var stars []starRun
	unclosed := map[int]bool{} // the lengths of backtick runs with no equal one ahead
	for at := 0; at < len(text); {
		switch text[at] {
		case '\\':
			at += escapeLength(text[at:])
		case '`':
			run := runLength(text[at:], "`")
			end := 0
			if !unclosed[run] {
				end = codeEnd(text, at+run, run)
			}
			if end == 0 {
				unclosed[run] = true
				at += run
				continue
			}
			t.spans[at] = end
			at = end
		case '*':
			run := newStarRun(text, at)
			stars = append(stars, run)
			at += run.count
		case '[':
			brackets = append(brackets, bracket{at: at, stars: len(stars), image: at > 0 && text[at-1] == '!'})
			at++
		case ']':
			at++
			if len(brackets) == 0 {
				continue
			}
			start := brackets[len(brackets)-1]
			brackets = brackets[:len(brackets)-1]
			url, end := linkTarget(text, at)
			if start.dead || end == 0 {
				continue
			}
			t.links[start.at] = inlineLink{at - 1, end, url}
			t.pairStars(stars[start.stars:])
			stars = stars[:start.stars]
			if !start.image {
				for i := range brackets {
					brackets[i].dead = brackets[i].dead || !brackets[i].image
				}
			}
			at = end
		default:
			at++
		}
	}
	t.pairStars(stars)
	return t
}

// escapeLength returns the length of what a backslash at the start of text covers:
// itself and the punctuation it escapes, if any.
func escapeLength(text string) int {
	if len(text) > 1 && strings.IndexByte(asciiPunctuation, text[1]) >= 0 {
		return 2
	}
	return 1
}

// runLength returns the length of the start of text that consists only of characters
// in chars.
func runLength(text, chars string) int { return len(text) - len(strings.TrimLeft(text, chars)) }

// codeEnd returns the end of the code span whose content starts at from, after a
// run of so many backticks, or 0 when no equal run ends it.
func codeEnd(text string, from, ticks int) int {
	for at := from; ; {
		next := strings.IndexByte(text[at:], '`')
		if next < 0 {
			return 0
		}
		run := runLength(text[at+next:], "`")
		at += next + run
		if run == ticks {
			return at
		}
	}
}

// linkTarget returns the URL in the parentheses at from, and their end, or 0 when no
// target of a link with a URL is there.
func linkTarget(text string, from int) (url string, end int) {
	at := from
	if !strings.HasPrefix(text[at:], "(") {
		return "", 0
	}
	at++
	at += runLength(text[at:], " \t\n")
	start := at
	if strings.HasPrefix(text[at:], "<") {
		for at++; ; {
			if at == len(text) || text[at] == '\n' || text[at] == '<' {
				return "", 0
			}
			if text[at] == '>' {
				break
			}
			at += escapeLengthAt(text, at)
		}
		url = strings.ReplaceAll(text[start+1:at], " ", "%20")
		at++
	} else {
		for depth := 0; at < len(text) && text[at] > ' ' && (text[at] != ')' || depth > 0); {
			switch text[at] {
			case '(':
				depth++
			case ')':
				depth--
			}
			at += escapeLengthAt(text, at)
		}
		url = text[start:at]
	}
	space := runLength(text[at:], " \t\n")
	at += space
	if space > 0 && at < len(text) && strings.IndexByte(`"'(`, text[at]) >= 0 {
		quote := text[at]
		if quote == '(' {
			quote = ')'
		}
		for at++; at < len(text) && text[at] != quote; {
			at += escapeLengthAt(text, at)
		}
		if at >= len(text) {
			return "", 0
		}
		at++
		at += runLength(text[at:], " \t\n")
	}
	if url == "" || at >= len(text) || text[at] != ')' {
		return "", 0
	}
	return escapedMark.ReplaceAllString(url, "$1"), at + 1
}

// escapeLengthAt returns the length of the character at a place in text, with the
// backslash that escapes it.
func escapeLengthAt(text string, at int) int {
	if text[at] == '\\' {
		return escapeLength(text[at:])
	}
	return 1
}

// starRun is a run of stars, of which count are not paired yet, from at on.
type starRun struct {
	at, count     int
	length        int // of the whole run
	opens, closes bool
}

func newStarRun(text string, at int) starRun {
	length := runLength(text[at:], "*")
	before, _ := utf8.DecodeLastRuneInString(text[:at])
	after, _ := utf8.DecodeRuneInString(text[at+length:])
	spaceBefore := at == 0 || unicode.IsSpace(before)
	spaceAfter := at+length == len(text) || unicode.IsSpace(after)
	markBefore, markAfter := isMark(before), isMark(after)
	return starRun{
		at: at, count: length, length: length,
		opens:  !spaceAfter && (!markAfter || spaceBefore || markBefore),
		closes: !spaceBefore && (!markBefore || spaceAfter || markAfter),
	}
}

func isMark(char rune) bool { return unicode.IsPunct(char) || unicode.IsSymbol(char) }

// closedBy reports whether a run can start what other ends. Two runs of which one
// can do both pair only when their lengths do not add up to a multiple of 3, or
// each is one.
func (r *starRun) closedBy(other *starRun) bool {
	if !r.opens || r.count == 0 {
		return false
	}
	both := r.closes || other.opens
	return !both || (r.length+other.length)%3 != 0 || r.length%3 == 0 && other.length%3 == 0
}

// pairStars pairs the runs of stars of one text.
func (t *inlineText) pairStars(runs []starRun) {
	for i := range runs {
		closing := &runs[i]
		for closing.closes && closing.count > 0 {
			from := i - 1
			for from >= 0 && !runs[from].closedBy(closing) {
				from--
			}
			if from < 0 {
				break
			}
			opening := &runs[from]
			width := min(2, opening.count, closing.count)
			start := opening.at + opening.count - width
			if width == 2 {
				t.strongs[start] = closing.at
			} else if opening.length > 1 || closing.length > 1 {
				t.italics[start], t.italics[closing.at] = true, true
			}
			opening.count -= width
			closing.count -= width
			closing.at += width
			for between := from + 1; between < i; between++ {
				runs[between].count = 0
			}
		}
	}
}

// convert converts the text from one place to another. Within a link's label no
// link starts.
func (t *inlineText) convert(from, to int, bold, inLabel bool) string {
	var converted strings.Builder
	for at := from; at < to; {
		link, linked := t.links[at]
		end, strong := t.strongs[at]
		switch code := t.spans[at]; {
		case code > 0:
			converted.WriteString(strings.ReplaceAll(t.text[at:code], "\n", codeBreak))
			at = code
		case linked:
			converted.WriteString(t.convertLink(at, link, bold, inLabel))
			at = link.end
		case strong:
			inner := t.convert(at+2, end, true, inLabel)
			if !bold {
				inner = boldLines(inner)
			}
			converted.WriteString(inner)
			at = end + 2
		case t.italics[at]:
			converted.WriteByte('_')
			at++
		case inLabel && t.text[at] == '!' && t.links[at+1].end > 0:
			at++
		case t.text[at] == '`':
			run := runLength(t.text[at:to], "`")
			converted.WriteString(t.text[at : at+run])
			at += run
		case t.text[at] == '\\':
			length := escapeLength(t.text[at:to])
			converted.WriteString(escapeMrkdwn(t.text[at : at+length]))
			at += length
		default:
			converted.WriteString(escapeMrkdwn(t.text[at : at+1]))
			at++
		}
	}
	return converted.String()
}

// convertLink converts the link whose label starts at from. An image in a label
// becomes its own label.
func (t *inlineText) convertLink(from int, link inlineLink, bold, inLabel bool) string {
	label := t.convert(from+1, link.label, true, true)
	breaks := strings.Repeat(joinedBreak, strings.Count(t.text[link.label:link.end], "\n"))
	if inLabel {
		return label + breaks
	}
	for at, end := range t.spans {
		if at > from && at < link.label && strings.ContainsAny(t.text[at:end], "<>\n") {
			// Slack would end the link within this code span, so the link goes behind the label.
			return t.convert(from+1, link.label, bold, true) + " (<" + escapeMrkdwn(link.url) + ">)" + breaks
		}
	}
	breaks += strings.Repeat(joinedBreak, strings.Count(label, "\n"))
	breaks += strings.Repeat(joinedBreak, strings.Count(label, joinedBreak))
	label = breakInLabel.ReplaceAllString(strings.ReplaceAll(label, joinedBreak, ""), " ")
	if label == "" {
		return "<" + escapeMrkdwn(link.url) + ">" + breaks
	}
	return "<" + escapeMrkdwn(link.url) + "|" + label + ">" + breaks
}

// boldLines makes each line of a converted text bold, since Slack ends a bold text
// at the end of its line.
func boldLines(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		inner := strings.Trim(line, " \t")
		if inner == "" {
			continue
		}
		at := strings.Index(line, inner)
		lines[i] = line[:at] + "*" + inner + "*" + line[at+len(inner):]
	}
	return strings.Join(lines, "\n")
}
