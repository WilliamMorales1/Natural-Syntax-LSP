package wiktionary

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"natural-syntax-ls/internal/postag"
)

var testSections = map[string]string{"Chinese": "zh"}

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDoNestedSyntacticMarkers(t *testing.T) {
	c := NewClient()
	c.HTTP.Transport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/api/rest_v1/page/definition/do":
			body = `{"en":[{"partOfSpeech":"Verb","language":"English","definitions":[
                {"definition":""},
                {"definition":"<span class=\"usage-label-sense\"></span> A syntactic marker.\n<ol><li>A syntactic marker in questions."},
                {"definition":"A syntactic marker in questions."},
                {"definition":"A syntactic marker in negations."},
                {"definition":"A syntactic marker for emphasis."},
                {"definition":"A syntactic marker that refers back to a verb."},
                {"definition":"Should; ought to."},
                {"definition":"Used to form the present progressive."},
                {"definition":""},
                {"definition":"To perform."}]}]}`
		case "/w/api.php":
			body = `{"query":{"pages":[{"revisions":[{"slots":{"main":{"content":"==English==\n====Verb====\n# {{lb|en|auxiliary}} A syntactic marker.\n## A syntactic marker in questions.\n##: Do you know?\n## A syntactic marker in negations.\n## A syntactic marker for emphasis.\n## A syntactic marker that refers back to a verb.\n## Should; ought to.\n## Used to form the present progressive.\n# To perform."}}}]}]}}`
		default:
			t.Fatalf("unexpected request %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	want := "1. A syntactic marker.\n" +
		"    - A syntactic marker in questions.\n" +
		"    - A syntactic marker in negations.\n" +
		"    - A syntactic marker for emphasis.\n" +
		"    - A syntactic marker that refers back to a verb.\n" +
		"    - Should; ought to.\n" +
		"    - Used to form the present progressive.\n" +
		"2. To perform."
	got, _, ok := c.FetchDef(t.Context(), "do", "en", "", postag.VB, postag.DepRoot)
	if !ok || got != want {
		t.Fatalf("FetchDef(do) = %q, want %q", got, want)
	}
}

func TestParseWikitext(t *testing.T) {
	text := "==Chinese==\n{{zh-forms}}\n===Etymology 1===\n====Definitions====\n{{head|zh|hanzi}}\n\n# to [[stop]]; to [[finish]]\n#* {{zh-x|a|b}}\n# {{lb|zh|literary}} {{l|en|already}}\n\n===Verb===\n# bad\n"
	got := parseWikitext(text, testSections)["zh"]
	if len(got) != 2 || got[1].PartOfSpeech != "Verb" || got[1].Definitions[0].Definition != "bad" {
		t.Fatalf("heading handling: %+v", got)
	}
	text = "==Chinese==\n===Adverb===\n{{head|zh|adverb}}\n\n# to [[stop]]; to [[finish]]\n#* {{zh-x|a|b}}\n# {{lb|zh|literary}} {{l|en|already}}\n"
	got = parseWikitext(text, testSections)["zh"]
	if len(got) != 1 || len(got[0].Definitions) != 2 || got[0].Definitions[0].Definition != "to stop; to finish" || got[0].Definitions[1].Definition != "(literary) already" {
		t.Fatalf("%+v", got)
	}
}

func TestParseHanziDefinitions(t *testing.T) {
	text := "==Chinese==\n===Etymology 1===\n====Definitions====\n{{head|zh|hanzi}}\n\n# to [[stop]]\n\n===Etymology 2===\n====Definitions====\n{{head|zh|adverb}}\n\n# already\n"
	got := parseWikitext(text, testSections)["zh"]
	if len(got) != 2 || got[0].PartOfSpeech != "Hanzi" || got[1].PartOfSpeech != "Adverb" {
		t.Fatalf("%+v", got)
	}
}

func TestMergeLabelsRestoresEmptyLabels(t *testing.T) {
	empty := `<span class="usage-label-sense" about="#mwt33"></span> <a href="/wiki/king">king</a>`
	payload := map[string][]entry{"fr": {{PartOfSpeech: "Noun", Language: "French", Definitions: []sense{{"king"}, {empty}, {empty}}}}}
	wiki := parseWikitext("==French==\n===Noun===\n# [[king]]\n# {{lb|fr|chess}} [[king]]\n# {{lb|fr|card games}} [[king]]\n", nil)
	mergeLabels(payload, wiki)
	got := payload["fr"][0].Definitions
	if got[0].Definition != "king" || got[1].Definition != "(chess) king" || got[2].Definition != "(card games) king" {
		t.Errorf("got %+v", got)
	}
}

func TestCleanWikitextKeepsLanguageLinks(t *testing.T) {
	got := cleanWikitext("{{zh-div|母}} {{lb|zh|Chinese linguistics}} /tr/~/ʈ/, the [[Middle Chinese]] [[initial]] of {{ltc-l|知}}")
	if want := "(Chinese linguistics) /tr/~/ʈ/, the Middle Chinese initial of 知"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
