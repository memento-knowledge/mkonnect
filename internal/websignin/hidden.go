package websignin

import (
	"html"
	"strings"
)

// extractHiddenFields returns the value of each named <input> field in an HTML page. It
// reads only <input> start tags, with attributes in any order, quoted with ' or " or
// unquoted, and decodes HTML entities in values. A name that is missing, or that appears
// twice with different values, makes the result unusable (ok is false): copying the wrong
// anti-forgery value would only fail the login later with a less precise code.
func extractHiddenFields(page string, names []string) (map[string]string, bool) {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	found := map[string]string{}
	for _, attrs := range inputTags(page) {
		name, ok := attrs["name"]
		if !ok || !want[name] {
			continue
		}
		value := attrs["value"]
		if prev, seen := found[name]; seen && prev != value {
			return nil, false
		}
		found[name] = value
	}
	for _, n := range names {
		if _, ok := found[n]; !ok {
			return nil, false
		}
	}
	return found, true
}

// inputTags returns the attributes of every <input ...> start tag in page. Attribute
// names are lower-cased; values are entity-decoded. The tag name is matched without
// case on the page's own bytes: case-folding a copy of the page can change its length
// (invalid UTF-8, or letters such as U+212A), so offsets into a folded copy are not
// offsets into the page.
func inputTags(page string) []map[string]string {
	const open = "<input"
	var tags []map[string]string
	for i := 0; i+len(open) <= len(page); {
		if !strings.EqualFold(page[i:i+len(open)], open) {
			i++
			continue
		}
		pos := i + len(open)
		if pos < len(page) && !isTagSpace(page[pos]) && page[pos] != '/' && page[pos] != '>' {
			i = pos
			continue
		}
		attrs, end := parseAttributes(page, pos)
		tags = append(tags, attrs)
		i = end
	}
	return tags
}

// parseAttributes reads attributes from page[pos:] up to the closing '>' and returns them
// with the index just after the tag. An unterminated tag ends at the end of the page.
func parseAttributes(page string, pos int) (map[string]string, int) {
	attrs := map[string]string{}
	i := pos
	for i < len(page) {
		for i < len(page) && (isTagSpace(page[i]) || page[i] == '/') {
			i++
		}
		if i >= len(page) {
			return attrs, i
		}
		if page[i] == '>' {
			return attrs, i + 1
		}
		nameStart := i
		for i < len(page) && !isTagSpace(page[i]) && page[i] != '=' && page[i] != '>' && page[i] != '/' {
			i++
		}
		name := strings.ToLower(page[nameStart:i])
		for i < len(page) && isTagSpace(page[i]) {
			i++
		}
		value := ""
		if i < len(page) && page[i] == '=' {
			i++
			for i < len(page) && isTagSpace(page[i]) {
				i++
			}
			value, i = readAttributeValue(page, i)
		}
		if _, dup := attrs[name]; !dup && name != "" {
			attrs[name] = html.UnescapeString(value)
		}
	}
	return attrs, i
}

func readAttributeValue(page string, i int) (string, int) {
	if i >= len(page) {
		return "", i
	}
	if q := page[i]; q == '"' || q == '\'' {
		end := strings.IndexByte(page[i+1:], q)
		if end < 0 {
			return page[i+1:], len(page)
		}
		return page[i+1 : i+1+end], i + 2 + end
	}
	start := i
	for i < len(page) && !isTagSpace(page[i]) && page[i] != '>' {
		i++
	}
	return page[start:i], i
}

func isTagSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}
