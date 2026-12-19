package wiktionary

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// The REST definition endpoint returns 404 for pages it cannot parse (Chinese {{head|zh|hanzi}}, Japanese {{ja-see}} stubs), so those are read from wikitext.

var (
	seeRe      = regexp.MustCompile(`\{\{(?:ja|zh)-see\|([^|}=]+)`)
	linkRe     = regexp.MustCompile(`\[\[(?:[^\]|]*\|)?([^\]]*)\]\]`)
	labelRe    = regexp.MustCompile(`\{\{(?:lb|lbl|label|context)\|[^|}]*\|([^}]*)\}\}`)
	glossRe    = regexp.MustCompile(`\{\{(?:l|m|mention|link|[a-z]{2,3}-l|n-g|non-gloss|gloss|gl|w|zh-m|q|qualifier|i)\|(?:[a-z-]+\|)?([^|}]*)(?:\|[^}]*)?\}\}`)
	origRe     = regexp.MustCompile(`\{\{zh-original\|[^|}]*\|([^{}]*)\}\}`)
	templateRe = regexp.MustCompile(`\{\{[^{}]*\}\}`)
	quoteRe    = regexp.MustCompile(`'{2,}`)
	headTplRe  = regexp.MustCompile(`^\{\{head\|[a-z-]+\|([a-z ]+)`)
	headingRe  = regexp.MustCompile(`^(={2,6})\s*([^=]+?)\s*={2,6}\s*$`)
)

func (c *Client) fetchWikitext(ctx context.Context, word string) (string, error) {
	q := url.Values{"action": {"query"}, "titles": {word}, "prop": {"revisions"}, "rvprop": {"content"}, "rvslots": {"main"}, "format": {"json"}, "formatversion": {"2"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://en.wiktionary.org/w/api.php?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", &StatusError{Word: word, StatusCode: resp.StatusCode, Status: resp.Status}
	}
	var r struct {
		Query struct {
			Pages []struct {
				Revisions []struct {
					Slots struct {
						Main struct {
							Content string `json:"content"`
						} `json:"main"`
					} `json:"slots"`
				} `json:"revisions"`
			} `json:"pages"`
		} `json:"query"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", err
	}
	if len(r.Query.Pages) == 0 || len(r.Query.Pages[0].Revisions) == 0 {
		return "", fmt.Errorf("wiktionary %q: %w", word, ErrNotFound)
	}
	return r.Query.Pages[0].Revisions[0].Slots.Main.Content, nil
}

// fetchViaWikitext builds a REST-shaped payload from page wikitext, following one {{ja-see}} or {{zh-see}} redirect.
func (c *Client) fetchViaWikitext(ctx context.Context, word string, depth int) (map[string][]entry, error) {
	text, err := c.fetchWikitext(ctx, word)
	if err != nil {
		return nil, err
	}
	payload := parseWikitext(text, c.sectionCodes())
	if len(payload) == 0 && depth < 2 {
		if m := seeRe.FindStringSubmatch(text); m != nil && m[1] != word {
			if p, err := c.fetchRemote(ctx, strings.TrimSpace(m[1])); err == nil {
				return p, nil
			}
			return c.fetchViaWikitext(ctx, strings.TrimSpace(m[1]), depth+1)
		}
	}
	if len(payload) == 0 {
		return nil, fmt.Errorf("wiktionary %q: no definitions: %w", word, ErrNotFound)
	}
	return payload, nil
}

// parseWikitext extracts definition lines under each language and part-of-speech heading.
func parseWikitext(text string, sections map[string]string) map[string][]entry {
	out := map[string][]entry{}
	var lang, pos string
	var cur *entry
	flush := func() {
		if cur != nil && len(cur.Definitions) > 0 {
			code := sections[cur.Language]
			if code == "" {
				code = "other"
			}
			out[code] = append(out[code], *cur)
		}
		cur = nil
	}
	for line := range strings.SplitSeq(text, "\n") {
		if m := headingRe.FindStringSubmatch(line); m != nil {
			flush()
			name := m[2]
			switch {
			case len(m[1]) == 2:
				lang, pos = name, ""
			case strings.EqualFold(name, "Definitions"):
				pos, cur = "Hanzi", &entry{PartOfSpeech: "Hanzi", Language: lang}
			case posNames[strings.ToLower(name)]:
				pos = name
				cur = &entry{PartOfSpeech: name, Language: lang}
			default:
				pos = ""
			}
			continue
		}
		if m := headTplRe.FindStringSubmatch(line); m != nil && cur != nil && cur.PartOfSpeech == "Hanzi" && posNames[m[1]] {
			cur.PartOfSpeech = strings.ToUpper(m[1][:1]) + m[1][1:]
		}
		if cur == nil || pos == "" || !strings.HasPrefix(line, "#") {
			continue
		}
		marker, gloss, ok := strings.Cut(line, " ")
		if !ok || strings.Trim(marker, "#") != "" {
			continue
		}
		if d := cleanWikitext(gloss); d != "" {
			cur.Definitions = append(cur.Definitions, sense{Definition: d})
			cur.depths = append(cur.depths, len(marker))
		}
	}
	flush()
	return out
}

var posNames = map[string]bool{
	"noun": true, "proper noun": true, "verb": true, "adjective": true, "adverb": true, "preposition": true,
	"postposition": true, "pronoun": true, "conjunction": true, "interjection": true, "particle": true,
	"numeral": true, "determiner": true, "article": true, "classifier": true, "counter": true, "prefix": true,
	"suffix": true, "symbol": true, "character": true, "han character": true, "phrase": true, "proverb": true,
	"idiom": true, "adnominal": true, "auxiliary verb": true, "participle": true, "letter": true,
}

func cleanWikitext(s string) string {
	for range 4 {
		next := labelRe.ReplaceAllString(s, "($1) ")
		next = origRe.ReplaceAllString(next, "$1")
		next = glossRe.ReplaceAllString(next, "$1")
		next = templateRe.ReplaceAllString(next, "")
		if next == s {
			break
		}
		s = next
	}
	s = strings.ReplaceAll(s, "(|", "(")
	s = strings.ReplaceAll(s, "|", ", ")
	s = linkRe.ReplaceAllString(s, "$1")
	s = quoteRe.ReplaceAllString(s, "")
	s = htmlTagRe.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(s), " ")
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") && strings.Count(s, "(") == 1 {
		return "" // a label with no gloss
	}
	return strings.TrimSpace(s)
}

// supplementWikitext adds the sections of languages whose entries the REST payload cannot parse, as it does for pages mixing parsable and unparsable languages.
func (c *Client) supplementWikitext(ctx context.Context, word string, payload map[string][]entry) {
	var want []string
	for _, l := range c.langs {
		if l.Wikitext && len(payload[l.Code]) == 0 && strings.ContainsFunc(word, func(r rune) bool { return unicode.Is(l.Script, r) }) {
			want = append(want, l.Code)
		}
	}
	if len(want) == 0 {
		return
	}
	text, err := c.fetchWikitext(ctx, word)
	if err != nil {
		return
	}
	for code, es := range parseWikitext(text, c.sectionCodes()) {
		if slices.Contains(want, code) {
			payload[code] = es
		}
	}
}

// sectionCodes maps each language's Wiktionary section heading to its code.
func (c *Client) sectionCodes() map[string]string {
	m := map[string]string{}
	for _, l := range c.langs {
		for _, s := range l.Sections {
			m[s] = l.Code
		}
	}
	return m
}

const emptyLabelMark = `usage-label-sense"`

// restoreLabels refills senses whose "(chess)"-style label the REST payload emptied, using the wikitext of the same entry.
func (c *Client) restoreLabels(ctx context.Context, word string, payload map[string][]entry) {
	need := false
	for _, es := range payload {
		for _, e := range es {
			for _, d := range e.Definitions {
				need = need || strings.Contains(d.Definition, emptyLabelMark) || nestedListRe.MatchString(d.Definition)
			}
		}
	}
	if !need {
		return
	}
	text, err := c.fetchWikitext(ctx, word)
	if err != nil {
		return
	}
	mergeLabels(payload, parseWikitext(text, c.sectionCodes()))
}

// mergeLabels restores labels and nesting from matching wikitext entries.
func mergeLabels(payload, wiki map[string][]entry) {
	byLang := map[string][]entry{}
	for _, es := range wiki {
		for _, e := range es {
			byLang[e.Language] = append(byLang[e.Language], e)
		}
	}
	seen := map[string]int{}
	for _, code := range slices.Sorted(maps.Keys(payload)) {
		es := payload[code]
		for i := range es {
			lang := es[i].Language
			k := seen[lang]
			seen[lang]++
			if k >= len(byLang[lang]) {
				continue
			}
			w := byLang[lang][k]
			if es[i].PartOfSpeech != w.PartOfSpeech {
				continue
			}
			if slices.ContainsFunc(w.depths, func(depth int) bool { return depth > 1 }) {
				// REST includes empty definitions for sense groups and truncates embedded child lists.
				var defs []sense
				for _, d := range es[i].Definitions {
					if stripHTML(d.Definition) != "" {
						defs = append(defs, d)
					}
				}
				if len(defs) == len(w.Definitions) {
					es[i].Definitions = defs
					es[i].depths = w.depths
				}
				continue
			}
			if len(es[i].Definitions) != len(w.Definitions) {
				continue
			}
			for j, d := range es[i].Definitions {
				if strings.Contains(d.Definition, emptyLabelMark) && w.Definitions[j].Definition != "" {
					es[i].Definitions[j].Definition = w.Definitions[j].Definition
				}
			}
		}
	}
}
