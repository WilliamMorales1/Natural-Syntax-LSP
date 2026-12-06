package lspserver

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"natural-syntax-ls/internal/inference"
	"natural-syntax-ls/internal/postag"
	"natural-syntax-ls/internal/tokenizer"
)

// contextModel tags every word from a hash of its whole chunk, so any stale chunk reuse shows up as a tag mismatch.
type contextModel struct{}

func (contextModel) PredictChunk(words []tokenizer.WordSpan) ([]postag.Token, error) {
	h := fnv.New32a()
	for _, w := range words {
		h.Write([]byte(w.Text + "\x00"))
	}
	seed := h.Sum32()
	toks := make([]postag.Token, 0, len(words))
	for i, w := range words {
		toks = append(toks, postag.Token{
			Word:        w.Text,
			Score:       1,
			Tag:         postag.PartOfSpeech((seed + uint32(i)) % postag.NumPartsOfSpeech),
			OffsetBegin: w.Begin,
			OffsetEnd:   w.End,
		})
	}
	return toks, nil
}

func (contextModel) Close() error { return nil }

const testURI = "file:///t.txt"

// syncTokens feeds text as the next version and blocks until its semantic tokens are ready.
func syncTokens(reg *documentRegistry, text string, version int32) []uint32 {
	return syncTokensURI(reg, testURI, text, version)
}

func hoverAt(t *testing.T, reg *documentRegistry, line, char uint32) *hoverQueryResult {
	t.Helper()
	res, err := reg.hover(t.Context(), testURI, line, char)
	if err != nil {
		t.Fatal(err)
	}
	if res == nil || res.tok == nil {
		t.Fatalf("no token at %d:%d", line, char)
	}
	return res
}

func TestIncrementalMatchesFresh(t *testing.T) {
	vocab := strings.Fields("change the state of a system we run fast and slow it")
	enders := []string{".", "!", "?", "\n\n", " ", " ", " ", " "}
	rng := rand.New(rand.NewPCG(1, 2))
	var words []string
	for range 600 {
		words = append(words, vocab[rng.IntN(len(vocab))], enders[rng.IntN(len(enders))])
	}

	inc := newDocumentRegistry(contextModel{})
	inc.workers = 3
	for v := range int32(200) {
		i := rng.IntN(len(words)/2) * 2
		switch rng.IntN(3) {
		case 0:
			words = slices.Insert(words, i, vocab[rng.IntN(len(vocab))], " ")
		case 1:
			words = slices.Delete(words, i, i+2)
		default:
			words[i+1] = enders[rng.IntN(len(enders))]
		}
		text := strings.Join(words, "")
		got := syncTokens(inc, text, v)
		want := syncTokens(newDocumentRegistry(contextModel{}), text, 0)
		if !slices.Equal(got, want) {
			t.Fatalf("version %d: incremental tokens differ from fresh run", v)
		}
	}
}

// dependentWords lists the words of a hover result's dependents.
func dependentWords(r *hoverQueryResult) []string {
	var out []string
	for _, d := range r.dependents {
		out = append(out, d.tok.Word)
	}
	return out
}

// TestEditRetagsAcrossOldChunkBoundary puts "change" at the last slot of an old fixed 200-word window, then inserts "of" after it, in every mode whose model is installed.
func TestEditRetagsAcrossOldChunkBoundary(t *testing.T) {
	if testing.Short() {
		t.Skip("model tests skipped with -short")
	}
	cfg, _ := os.UserConfigDir()
	dir := filepath.Join(cfg, "natural-syntax-ls")
	lib := filepath.Join(dir, "lib", "libonnxruntime.so")
	if _, err := os.Stat(lib); err != nil {
		t.Skipf("missing %s", lib)
	}
	inference.SetORTLibPath(lib)

	// 49 four-token sentences fill words 0-195, so "Consider this:" puts "change" at word 199.
	filler := strings.Repeat("The dog runs. ", 49) + "Consider this: "
	before := filler + "change the state."
	after := filler + "change of the state."
	col := uint32(len([]rune(filler)))
	if w := tokenizer.BasicTokenize(before); w[inference.ChunkSize-1].Text != "change" {
		t.Fatalf("setup: word %d is %q, want change", inference.ChunkSize-1, w[inference.ChunkSize-1].Text)
	}

	modes := []struct {
		name  string
		load  func() (predictor, error)
		check func(t *testing.T, before, after *hoverQueryResult)
	}{
		{"pos", func() (predictor, error) {
			return inference.NewPOSModel(modelFiles(dir, "bert_base"))
		}, func(t *testing.T, b, a *hoverQueryResult) {
			if b.tok.Tag == a.tok.Tag {
				t.Errorf("change kept tag %v", b.tok.Tag)
			}
			t.Logf("change: %v -> %v", b.tok.Tag, a.tok.Tag)
		}},
		{"semantic", func() (predictor, error) {
			inference.InitSemantic(384)
			return inference.NewEmbeddingModel(modelFiles(dir, "multilingual_minilm"))
		}, func(t *testing.T, b, a *hoverQueryResult) {
			// Re-embedding is checked on the stored embedding: a sub-visible shift can snap to the same color.
			t.Logf("change: %s -> %s", b.tok.Color, a.tok.Color)
		}},
		{"dependency", func() (predictor, error) {
			return inference.NewDependencyModel(modelFiles(dir, "en_ewt_electra_base_dependency"))
		}, func(t *testing.T, b, a *hoverQueryResult) {
			if !slices.Contains(dependentWords(a), "state") {
				t.Errorf("state not a dependent of change: %v", dependentWords(a))
			}
			t.Logf("change: %v deps %v -> %v deps %v", b.tok.Deprel, dependentWords(b), a.tok.Deprel, dependentWords(a))
		}},
	}
	for _, md := range modes {
		t.Run(md.name, func(t *testing.T) {
			m, err := md.load()
			if err != nil {
				t.Skip(err)
			}
			t.Cleanup(func() { m.Close() })

			inc := newDocumentRegistry(m)
			syncTokens(inc, before, 1)
			hb := hoverAt(t, inc, 0, col)
			eb := embeddingAt(inc, col)
			got := syncTokens(inc, after, 2)
			ha := hoverAt(t, inc, 0, col)
			if md.name == "semantic" && slices.Equal(eb, embeddingAt(inc, col)) {
				t.Error("change kept its embedding")
			}

			fresh := newDocumentRegistry(m)
			want := syncTokens(fresh, after, 1)
			if !slices.Equal(got, want) {
				t.Errorf("incremental tokens differ from fresh run")
			}
			hf := hoverAt(t, fresh, 0, col)
			// Semantic colors depend on edit history (the plane is refit from its previous fit), so only the other fields must match a fresh run.
			if ha.tok.Tag != hf.tok.Tag || (md.name != "semantic" && ha.tok.Color != hf.tok.Color) || ha.tok.Deprel != hf.tok.Deprel || !slices.Equal(dependentWords(ha), dependentWords(hf)) {
				t.Errorf("change: incremental %+v, fresh %+v", *ha.tok, *hf.tok)
			}
			md.check(t, hb, ha)
		})
	}
}

// countingModel is contextModel plus a count of PredictChunk calls, to prove unchanged chunks are reused.
type countingModel struct {
	contextModel
	calls atomic.Int64
}

func (m *countingModel) PredictChunk(words []tokenizer.WordSpan) ([]postag.Token, error) {
	m.calls.Add(1)
	return m.contextModel.PredictChunk(words)
}

func syncTokensURI(reg *documentRegistry, uri, text string, version int32) []uint32 {
	reg.update(&textItem{uri: uri, text: text, version: version})
	data, err := reg.semanticTokens(context.Background(), uri)
	if err != nil {
		panic(err)
	}
	return data
}

func TestRegistryRepredictsOnlyChangedChunks(t *testing.T) {
	paras := []string{"First para here.", "Second one now.", "Third block of text.", "Fourth and so on.", "Fifth and last."}
	doc := func(ps []string) string { return strings.Join(ps, "\n\n") }
	m := &countingModel{}
	reg := newDocumentRegistry(m)
	reg.workers = 2

	steps := []struct {
		name  string
		paras []string
		calls int64
	}{
		{"open", paras, 5},
		{"edit one paragraph", []string{paras[0], paras[1], "Third block of edited text.", paras[3], paras[4]}, 1},
		{"insert paragraph at top", []string{"Brand new intro.", paras[0], paras[1], "Third block of edited text.", paras[3], paras[4]}, 1},
		{"delete a paragraph", []string{"Brand new intro.", paras[0], "Third block of edited text.", paras[3], paras[4]}, 0},
		{"move a paragraph", []string{paras[4], "Brand new intro.", paras[0], "Third block of edited text.", paras[3]}, 0},
		{"merge two paragraphs", []string{paras[4], "Brand new intro.\n" + paras[0], "Third block of edited text.", paras[3]}, 1},
		{"duplicate a paragraph", []string{paras[4], paras[4], paras[4]}, 0},
	}
	for v, st := range steps {
		before := m.calls.Load()
		got := syncTokens(reg, doc(st.paras), int32(v))
		if calls := m.calls.Load() - before; calls != st.calls {
			t.Errorf("%s: %d chunk predictions, want %d", st.name, calls, st.calls)
		}
		if want := syncTokens(newDocumentRegistry(contextModel{}), doc(st.paras), 0); !slices.Equal(got, want) {
			t.Errorf("%s: tokens differ from fresh run", st.name)
		}
	}
}

func TestRegistryIgnoresStaleVersion(t *testing.T) {
	reg := newDocumentRegistry(contextModel{})
	want := syncTokens(reg, "new text here.", 5)
	if got := syncTokens(reg, "old text from before the edit.", 3); !slices.Equal(got, want) {
		t.Error("older version replaced newer document")
	}
}

func TestRegistryDiscard(t *testing.T) {
	reg := newDocumentRegistry(contextModel{})
	syncTokens(reg, "some words.", 1)
	reg.discard(testURI)
	if res, _ := reg.hover(t.Context(), testURI, 0, 0); res != nil {
		t.Errorf("hover after close: %+v", res.tok)
	}
	// Reopening at version 1 must work again after close.
	if got := syncTokens(reg, "some words.", 1); len(got) == 0 {
		t.Error("reopened document has no tokens")
	}
}

func TestRegistryHoverMisses(t *testing.T) {
	reg := newDocumentRegistry(contextModel{})
	syncTokens(reg, "one two\n\nthree", 1)
	for _, pos := range [][2]uint32{{0, 3}, {1, 0}, {9, 0}, {0, 99}} {
		if res, _ := reg.hover(t.Context(), testURI, pos[0], pos[1]); res != nil {
			t.Errorf("hover at %v hit %q", pos, res.tok.Word)
		}
	}
	if res, _ := reg.hover(t.Context(), "file:///never-opened", 0, 0); res != nil {
		t.Error("hover on unknown document returned a token")
	}
}

// TestRegistryManyDocuments edits several documents at once with parallel chunk workers; each must match a fresh run.
func TestRegistryManyDocuments(t *testing.T) {
	reg := newDocumentRegistry(contextModel{})
	reg.workers = 4
	words := strings.Fields("the a dog cat runs sat . ! \n\n")
	var wg sync.WaitGroup
	for d := range 6 {
		wg.Go(func() {
			uri := fmt.Sprintf("file:///doc%d.txt", d)
			rng := rand.New(rand.NewPCG(9, uint64(d)))
			var text string
			for v := range int32(20) {
				var sb strings.Builder
				for range 50 + d*40 {
					sb.WriteString(words[rng.IntN(len(words))])
					sb.WriteByte(' ')
				}
				text = sb.String()
				syncTokensURI(reg, uri, text, v)
			}
			got := syncTokensURI(reg, uri, text, 99)
			if want := syncTokens(newDocumentRegistry(contextModel{}), text, 0); !slices.Equal(got, want) {
				t.Errorf("%s differs from fresh run", uri)
			}
		})
	}
	wg.Wait()
}

const clusterDim = 16

// clusterModel embeds each word near one of four cluster centers spanning e0/e1, so a document has a clear principal plane.
type clusterModel struct{ contextModel }

func (m clusterModel) EmbedChunk(words []tokenizer.WordSpan) ([]postag.Token, [][]float32, error) {
	toks, _ := m.PredictChunk(words)
	embeds := make([][]float32, len(toks))
	for i, t := range toks {
		h := fnv.New64a()
		h.Write([]byte(t.Word))
		rng := rand.New(rand.NewPCG(h.Sum64(), 0))
		v := make([]float32, clusterDim)
		for k := range v {
			v[k] = 0.2 * float32(rng.NormFloat64())
		}
		v[int(h.Sum64()%2)] += []float32{-3, 3}[h.Sum64()/2%2]
		var n float32
		for _, x := range v {
			n += x * x
		}
		for k := range v {
			v[k] /= float32(math.Sqrt(float64(n)))
		}
		toks[i].Color = inference.EmbeddingToColor(v)
		embeds[i] = v
	}
	return toks, embeds, nil
}

func storeTokens(reg *documentRegistry, uri string) []postag.Token {
	var out []postag.Token
	reg.do(func() { out = slices.Clone(reg.stores[uri].doc.tokens) })
	return out
}

// modelFiles returns slug's model and tokenizer file (_tokenizer.json, else _vocab.txt), from the setup.sh layout (models/<slug>/) if present, else flat in dir.
func modelFiles(dir, slug string) (string, string) {
	if sub := filepath.Join(dir, "models", slug); dirExists(sub) {
		dir = sub
	}
	// WordPiece models also ship a _tokenizer.json config sidecar, which is not a vocab.
	vocab := filepath.Join(dir, slug+"_vocab.txt")
	if _, err := os.Stat(vocab); err != nil {
		vocab = filepath.Join(dir, slug+"_tokenizer.json")
	}
	return filepath.Join(dir, slug+".onnx"), vocab
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func hexDist(a, b string) int {
	d := 0
	for i := 1; i < 7; i += 2 {
		x, _ := strconv.ParseUint(a[i:i+2], 16, 8)
		y, _ := strconv.ParseUint(b[i:i+2], 16, 8)
		d = max(d, int(x)-int(y), int(y)-int(x))
	}
	return d
}

func TestModelEditLatency(t *testing.T) {
	if testing.Short() {
		t.Skip("model tests skipped with -short")
	}
	cfg, err := os.UserConfigDir()
	if err != nil {
		t.Skipf("no user config dir: %v", err)
	}
	dir := filepath.Join(cfg, "natural-syntax-ls")
	lib := filepath.Join(dir, "lib", "libonnxruntime.so")
	if _, err := os.Stat(lib); err != nil {
		t.Skipf("missing %s", lib)
	}
	inference.SetORTLibPath(lib)
	inference.InitSemantic(384)
	model, err := inference.NewEmbeddingModel(modelFiles(dir, "multilingual_minilm"))
	if err != nil {
		t.Skipf("semantic model unavailable: %v", err)
	}
	t.Cleanup(func() { model.Close() })

	reg := newDocumentRegistry(model)
	text := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 12)
	syncTokens(reg, text, 1) // Load model and warm up inference before measuring.

	started := time.Now()
	syncTokens(reg, strings.Replace(text, "fox", "wolf", 1), 2)
	elapsed := time.Since(started)
	const maxEditLatency = 2 * time.Second
	if elapsed > maxEditLatency {
		t.Fatalf("single-chunk semantic edit took %v; maximum is %v", elapsed, maxEditLatency)
	}
}

func TestRegistrySemanticColorsStableAcrossEdits(t *testing.T) {
	inference.InitSemantic(clusterDim)
	vocab := strings.Fields("dog cat bird fish tree rock river cloud king queen run jump red blue seven twelve")
	rng := rand.New(rand.NewPCG(7, 8))
	var sb strings.Builder
	for i := range 300 {
		sb.WriteString(vocab[rng.IntN(len(vocab))])
		if i%12 == 11 {
			sb.WriteString(". ")
		} else {
			sb.WriteByte(' ')
		}
	}
	text := sb.String()

	reg := newDocumentRegistry(clusterModel{})
	syncTokens(reg, text, 1)
	before := storeTokens(reg, testURI)
	for _, tok := range before {
		if tok.Color == "" || tok.Description != "Semantic color "+tok.Color {
			t.Fatalf("token %q: color %q, description %q", tok.Word, tok.Color, tok.Description)
		}
	}
	if fixed := (clusterModel{}).fixedColors(text); slices.Equal(colorsOf(before), fixed) {
		t.Error("colors still come from the fixed plane")
	}

	syncTokens(reg, text+"river cloud king jump red seven fish dog.", 2)
	after := storeTokens(reg, testURI)
	moved := 0
	for i, tok := range before {
		if hexDist(tok.Color, after[i].Color) > 8 {
			moved++
		}
	}
	if moved > len(before)/10 {
		t.Errorf("%d of %d existing words changed color after appending a sentence", moved, len(before))
	}
}

func (m clusterModel) fixedColors(text string) []string {
	toks, _, _ := m.EmbedChunk(tokenizer.BasicTokenize(text))
	return colorsOf(toks)
}

func colorsOf(toks []postag.Token) []string {
	out := make([]string, len(toks))
	for i, t := range toks {
		out[i] = t.Color
	}
	return out
}

// embeddingAt returns a copy of the stored embedding of the token starting at offset, or nil.
func embeddingAt(reg *documentRegistry, offset uint32) []float32 {
	var out []float32
	reg.do(func() {
		for _, cr := range reg.stores[testURI].chunkResults {
			for i, tok := range cr.tokens {
				if tok.OffsetBegin == offset && i < len(cr.embeds) {
					out = slices.Clone(cr.embeds[i])
					return
				}
			}
		}
	})
	return out
}

// TestChunkKeyBlockStart checks that turning prose lines into list items changes the cache key, since sentence splits differ even though the words match.
func TestChunkKeyBlockStart(t *testing.T) {
	prose := tokenizer.BasicTokenize("a - b\n- c")
	list := tokenizer.BasicTokenize("a\n- b\n- c")
	if chunkKey(prose) == chunkKey(list) {
		t.Errorf("same key %x for different block starts", chunkKey(list))
	}
}

func TestHoverWaitsForRun(t *testing.T) {
	reg := newDocumentRegistry(contextModel{})
	reg.update(&textItem{uri: testURI, text: "one two three.", version: 1})
	res, err := reg.hover(t.Context(), testURI, 0, 1)
	if err != nil || res == nil || res.tok.Word != "one" {
		t.Fatalf("hover = %+v, %v", res, err)
	}
}

func TestRegistryCloseReleasesWaiters(t *testing.T) {
	reg := newDocumentRegistry(contextModel{})
	store := &documentStore{processing: true, run: &run{done: make(chan struct{})}}
	reg.stores[testURI] = store
	errc := make(chan error, 1)
	go func() {
		_, err := reg.semanticTokens(t.Context(), testURI)
		errc <- err
	}()
	reg.Close()
	if err := <-errc; !errors.Is(err, errClosed) {
		t.Errorf("err = %v, want errClosed", err)
	}
}

func TestDiscardSupersedesWaiter(t *testing.T) {
	reg := newDocumentRegistry(contextModel{})
	reg.stores[testURI] = &documentStore{processing: true, run: &run{done: make(chan struct{})}}
	errc := make(chan error, 1)
	go func() {
		_, err := reg.semanticTokens(t.Context(), testURI)
		errc <- err
	}()
	// Discard may land before the waiter registers; either way the waiter must not hang.
	reg.discard(testURI)
	if err := <-errc; err != nil && !errors.Is(err, errSuperseded) {
		t.Errorf("err = %v", err)
	}
}

func TestWaiterHonorsContext(t *testing.T) {
	reg := newDocumentRegistry(contextModel{})
	reg.stores[testURI] = &documentStore{processing: true, run: &run{done: make(chan struct{})}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := reg.semanticTokens(ctx, testURI); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want Canceled", err)
	}
}

// gateModel blocks any chunk starting with "Second" until released.
type gateModel struct {
	contextModel
	release chan struct{}
}

func (m gateModel) PredictChunk(words []tokenizer.WordSpan) ([]postag.Token, error) {
	if len(words) > 0 && words[0].Text == "Second" {
		<-m.release
	}
	return m.contextModel.PredictChunk(words)
}

func TestHoverWaitsForUnanalysedChunk(t *testing.T) {
	m := gateModel{release: make(chan struct{})}
	reg := newDocumentRegistry(m)
	reg.update(&textItem{uri: testURI, text: "First para here.\n\nSecond one now.", version: 1})
	for partial := false; !partial; {
		reg.do(func() { s := reg.stores[testURI]; partial = s != nil && s.doc != nil && s.processing })
		time.Sleep(time.Millisecond)
	}
	type out struct {
		res *hoverQueryResult
		err error
	}
	done := make(chan out)
	go func() {
		res, err := reg.hover(t.Context(), testURI, 2, 1)
		done <- out{res, err}
	}()
	time.Sleep(20 * time.Millisecond)
	close(m.release)
	o := <-done
	if o.err != nil || o.res == nil || o.res.tok.Word != "Second" {
		t.Fatalf("hover = %+v, %v", o.res, o.err)
	}
}

func TestShortLineBorrowsEarlierLanguage(t *testing.T) {
	detect := func(s string) string {
		switch {
		case strings.Contains(s, "bonjour"):
			return "fr"
		case strings.Contains(s, "hello"):
			return "en"
		}
		return ""
	}
	doc := &document{text: "bonjour tout le monde\nok\n\nhello there\nhm"}
	for _, c := range []struct {
		off  int
		want string
	}{{0, "fr"}, {22, "fr"}, {28, "en"}, {40, "en"}} {
		if got := doc.lineLanguage(c.off, detect); got != c.want {
			t.Errorf("offset %d: %q, want %q", c.off, got, c.want)
		}
	}
	far := &document{text: "bonjour\n1\n2\n3\n4\n5\n6\nx"}
	if got := far.lineLanguage(len([]rune(far.text))-1, detect); got != "" {
		t.Errorf("beyond lookback = %q, want none", got)
	}
}

type fixedTagModel struct{ tag postag.PartOfSpeech }

func (m fixedTagModel) PredictChunk(words []tokenizer.WordSpan) ([]postag.Token, error) {
	toks := make([]postag.Token, 0, len(words))
	for _, w := range words {
		toks = append(toks, postag.Token{Word: w.Text, Score: 1, Tag: m.tag, OffsetBegin: w.Begin, OffsetEnd: w.End})
	}
	return toks, nil
}

func (fixedTagModel) Close() error { return nil }

func TestRegistrySwitchesModelAndRefreshes(t *testing.T) {
	base, alt := fixedTagModel{postag.NN}, fixedTagModel{postag.VB}
	reg := newDocumentRegistry(base)
	ready := false
	reg.pick = func(text string, cur predictor) predictor {
		if ready && strings.Contains(text, "hund") {
			return alt
		}
		return cur
	}
	const text = "der hund läuft schnell."
	before := syncTokens(reg, text, 1)
	if got := reg.stores[testURI].model; got != predictor(base) {
		t.Fatalf("model before load = %v, want base", got)
	}
	ready = true
	reg.refresh()
	after, err := reg.semanticTokens(t.Context(), testURI)
	if err != nil {
		t.Fatal(err)
	}
	if reg.stores[testURI].model != predictor(alt) {
		t.Fatal("document did not move to the switched model")
	}
	if slices.Equal(before, after) {
		t.Error("tokens unchanged after switching model")
	}
}

func TestRegistryWaitsForLanguageModel(t *testing.T) {
	for _, loads := range []bool{true, false} {
		base, alt := &countingModel{}, &countingModel{}
		reg := newDocumentRegistry(base)
		ready := false
		reg.pick = func(_ string, cur predictor) predictor {
			switch {
			case !ready:
				return nil
			case loads:
				return alt
			}
			return cur
		}
		if got := syncTokens(reg, "der hund läuft.", 1); got != nil {
			t.Errorf("tokens before load = %v, want none", got)
		}
		if base.calls.Load() != 0 || alt.calls.Load() != 0 {
			t.Fatal("a model ran before the language's model was ready")
		}
		ready = true
		reg.refresh()
		if _, err := reg.semanticTokens(t.Context(), testURI); err != nil {
			t.Fatal(err)
		}
		want, other := alt, base
		if !loads {
			want, other = base, alt
		}
		if want.calls.Load() != 1 || other.calls.Load() != 0 {
			t.Errorf("loads=%v: want %d, other %d calls; want 1 and 0", loads, want.calls.Load(), other.calls.Load())
		}
	}
}

func TestRegistryResetRepredictsEverything(t *testing.T) {
	m := &countingModel{}
	reg := newDocumentRegistry(m)
	syncTokens(reg, "First para here.\n\nSecond one now.", 1)
	before := m.calls.Load()
	reg.reset()
	if _, err := reg.semanticTokens(t.Context(), testURI); err != nil {
		t.Fatal(err)
	}
	if got := m.calls.Load() - before; got != 2 {
		t.Errorf("reset ran %d chunk predictions, want 2", got)
	}
}

func TestScriptSignatureChangesWithFile(t *testing.T) {
	dir := t.TempDir()
	a := scriptSignature([]string{dir})
	if err := os.WriteFile(filepath.Join(dir, "x.lua"), []byte("return {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b := scriptSignature([]string{dir}); a == b {
		t.Error("signature ignored a new script")
	}
}

// firstCallGate blocks the first PredictChunk call until released.
type firstCallGate struct {
	contextModel
	once    sync.Once
	release chan struct{}
}

func (m *firstCallGate) PredictChunk(words []tokenizer.WordSpan) ([]postag.Token, error) {
	m.once.Do(func() { <-m.release })
	return m.contextModel.PredictChunk(words)
}

// Fast typing queues a version behind the in-flight pass; a request made after it must get the queued version's tokens, not the older pass's.
func TestSemanticTokensWaitForQueuedVersion(t *testing.T) {
	m := &firstCallGate{release: make(chan struct{})}
	reg := newDocumentRegistry(m)
	reg.update(&textItem{uri: testURI, text: "one two", version: 1})
	reg.update(&textItem{uri: testURI, text: "one two three four", version: 2})
	got := make(chan []uint32)
	go func() {
		data, err := reg.semanticTokens(t.Context(), testURI)
		if err != nil {
			t.Error(err)
		}
		got <- data
	}()
	time.Sleep(20 * time.Millisecond)
	close(m.release)
	want := syncTokens(newDocumentRegistry(contextModel{}), "one two three four", 2)
	if data := <-got; !slices.Equal(data, want) {
		t.Errorf("tokens = %v, want %v (latest version)", data, want)
	}
}

func TestHoverWaitsForQueuedVersion(t *testing.T) {
	m := &firstCallGate{release: make(chan struct{})}
	reg := newDocumentRegistry(m)
	reg.update(&textItem{uri: testURI, text: "one two", version: 1})
	reg.update(&textItem{uri: testURI, text: "xx one two", version: 2})
	go func() { time.Sleep(20 * time.Millisecond); close(m.release) }()
	if res := hoverAt(t, reg, 0, 1); res.tok.Word != "xx" {
		t.Errorf("hover word = %q, want %q", res.tok.Word, "xx")
	}
}

// Pushed colors are the client's only update in semantic mode, so the last push must be the latest finished doc, never an older partial.
func TestLastPushIsLatestDoc(t *testing.T) {
	for range 15 {
		reg := newDocumentRegistry(contextModel{})
		reg.workers = 4
		var mu sync.Mutex
		var last *document
		reg.onDocReady = func(_ string, doc *document) {
			time.Sleep(time.Duration(rand.IntN(200)) * time.Microsecond)
			mu.Lock()
			last = doc
			mu.Unlock()
		}
		var text string
		for v := range int32(8) {
			text += fmt.Sprintf("Para %d here.\n\n", v)
			reg.update(&textItem{uri: testURI, text: text, version: v})
		}
		if _, err := reg.semanticTokens(t.Context(), testURI); err != nil {
			t.Fatal(err)
		}
		var want *document
		reg.do(func() { want = reg.stores[testURI].doc })
		lastPush := func() *document { mu.Lock(); defer mu.Unlock(); return last }
		for deadline := time.Now().Add(time.Second); lastPush() != want && time.Now().Before(deadline); {
			time.Sleep(100 * time.Microsecond)
		}
		// Older docs still in flight would land now.
		time.Sleep(time.Millisecond)
		if got := lastPush(); got != want {
			t.Fatalf("last push version %d with %d tokens, want final version %d with %d tokens", got.version, len(got.tokens), want.version, len(want.tokens))
		}
	}
}
