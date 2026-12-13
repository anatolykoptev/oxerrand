package engine

// Process-question bias for the extractive answer. The pool below is lifted
// from a live "what happens during a TLS 1.3 handshake" run: the overview and
// meta sentences out-score the mechanism sentences on e5 cosine (they repeat
// the query's own words), so cosine alone answers with page talk. Mutations
// are FILE:LINE call sites; each was run RED before landing (see the PR).

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestIsProcessQuery(t *testing.T) {
	cases := []struct {
		q    string
		want bool
	}{
		{"what happens during a TLS 1.3 handshake", true},
		{"how does the OAuth 2.0 authorization code flow work", true},
		{"how does HTTP/2 multiplexing work over a single TCP connection", true},
		{"how do SPF DKIM and DMARC work together for email authentication", true},
		{"what is MVCC in databases and how does it work", true},
		{"как работает фотосинтез у растений", true},
		{"что происходит при установке TLS-соединения", true},
		{"explain DNS resolution step by step", true},
		{"how does DNS resolution work from stub resolver to authoritative server", true},
		{"how does an LRU cache work and what data structures implement it", true},
		{"how does the cache work and pricing?", false},
		{"what happens when you type a URL into the browser", true},
		{"what happens in the browser after you press enter", true},
		// Not mechanisms: a pronoun subject with a trailing noun, a contingency,
		// a consequence for the asker, "work" as a noun or an unrelated verb.
		{"how does it work pricing", false},
		{"what happens if I miss a payment", false},
		{"what happens when I miss a payment", false},
		{"what happens after we deploy", false},
		{"что происходит когда я пропускаю платёж", false},
		{"what happens during my surgery", false},
		{"what happens in the event I miss a payment", false},
		{"what happens when a customer cancels my order", false},
		{"what happens when someone sends me a file", false},
		{"what happens when you and I disagree", false},
		{"what happens after the deploy that we started", false},
		{"что происходит когда у меня заканчиваются деньги", false},
		{"что происходит после того как я пропустил платёж", false},
		// A first-person word outside the consequence clause does not make
		// the mechanism personal (#390).
		{"What happens during a TLS handshake when I inspect the certificate?", true},
		{"what happens in the kernel when my process calls fork", true},
		{"что происходит при установке TLS-соединения, когда я открываю сайт", true},
		// A nested timing clause after a preposition that is ITSELF a
		// subordinator ("when", "после", "before") belongs to the scenario
		// clause, so its first-person word still makes the question a
		// consequence for the asker (#533). After a mechanism-noun-phrase
		// preposition ("during", "при") the nested clause is cut.
		{"what happens when the bank charges a fee before I get paid", false},
		{"что происходит когда банк списывает комиссию после того как я получаю зарплату", false},
		{"what happens when the deploy finishes before we notify users", false},
		{"what happens after the build passes while I sleep", false},
		{"what happens during a TLS handshake before the client sends data", true},
		{"что происходит при TLS-рукопожатии перед тем как клиент отправляет данные", true},
		{"what happens if the server crashes", false},
		{"how does work from home affect productivity", false},
		// "function" / "works" as a noun or inside a relative clause.
		{"how to implement a hash function", false},
		{"how many arguments can a Go function accept", false},
		{"how can I call a function", false},
		{"how is a function defined in Go", false},
		{"how do I write a function that works with generics", false},
		{"how does a hash function work", true},
		{"how does the immune system function", true},
		{"how does the scheduler work with cgroups", true},
		{"how to make this work with docker", false},
		{"how much does it cost to work with a lawyer", false},
		{"what is the difference between git rebase and git merge", false},
		{"what does go mod tidy do and when should you run it", false},
		{"how to install go on ubuntu", false},
		{"как устроены слои docker образа и зачем они нужны", false},
		{"compare token bucket and sliding window rate limiting algorithms", false},
	}
	for _, c := range cases {
		if got := isProcessQuery(c.q); got != c.want {
			t.Errorf("isProcessQuery(%q) = %v, want %v", c.q, got, c.want)
		}
	}
}

// Each prior moves a sentence the right way, English and Russian, and a bare
// noun that merely spells a cue verb ("the POST request", "sign into") earns
// nothing.
func TestProcessBias(t *testing.T) {
	terms := topicTerms("what happens during a TLS 1.3 handshake")
	plain := processBias("Servers keep a list of supported cipher suites for later use.", terms)

	meta := []string{
		"This article traces the TLS 1.3 handshake message by message.",
		"In this guide, you'll learn exactly how it works and when to use each mode.",
		"When it comes to TLS 1.3 though, its handshake process is what has people buzzing.",
		"Every engineer should understand the protocol because it underpins HTTPS.",
		"Few can explain what actually happens under the hood.",
		"В этой статье мы разберём, как устроено соединение.",
	}
	for _, s := range meta {
		if got := processBias(s, terms); got >= plain-processMetaPenalty/2 {
			t.Errorf("meta sentence not penalised (bias %.3f vs plain %.3f): %q", got, plain, s)
		}
	}

	cue := []string{
		"The server sends its certificate chain, then signs a hash of the handshake.",
		"Both sides compute the same shared secret and derive handshake keys.",
		"Клиент отправляет серверу ключ, а сервер проверяет сертификат.",
	}
	for _, s := range cue {
		if got := processBias(s, terms); got <= plain {
			t.Errorf("process sentence not rewarded (bias %.3f vs plain %.3f): %q", got, plain, s)
		}
	}

	// Restatement: same length, but one is mostly the topic's own words.
	restate := processBias("The TLS handshake is the handshake that TLS performs.", terms)
	novel := processBias("The server picks one cipher suite from the offered list.", terms)
	if restate >= novel {
		t.Errorf("restating the topic must score below novel content: %.3f vs %.3f", restate, novel)
	}

	// Noun uses of cue spellings earn no bonus.
	for _, s := range []string{
		"The POST request carries the form body to the endpoint.",
		"You can sign into the dashboard with a work account.",
		"A request is queued until a worker becomes free.",
	} {
		if got := processBias(s, terms); got > processCueBonus/2 {
			t.Errorf("noun use earned a cue bonus (%.3f): %q", got, s)
		}
	}
}

// A sentence that repeats the topic but says something about it is a
// definition or a mechanism, not a restatement: no penalty. Only the
// content-poor echo of the question pays.
// Mutation: embedding_answer_process.go processBias — drop the
// `&& novel < processRestateNovelMax` condition (penalise every restatement).
func TestProcessBias_TopicBearingSentenceIsNotPenalised(t *testing.T) {
	terms := topicTerms("how does the Calvin cycle work in photosynthesis")
	def := "The Calvin cycle fixes carbon dioxide into sugar: each turn of the Calvin cycle uses ATP and NADPH from the light reactions."
	if got := processBias(def, terms); got < 0 {
		t.Errorf("topic-bearing mechanism sentence penalised (%.3f): %q", got, def)
	}
	echo := "The Calvin cycle in photosynthesis is the Calvin cycle."
	if got := processBias(echo, terms); got >= -processRestateWeight/4 {
		t.Errorf("pure echo of the question not penalised (%.3f): %q", got, echo)
	}
}

// Topic matching is symmetric on inflection: a Russian query term in the
// genitive ("Кальвина") must match the nominative in the sentence, and the
// other way round.
// Mutation: embedding_answer_process.go isQueryTerm — compare with
// strings.HasPrefix(tok, t) instead of sameStem(tok, t).
func TestProcessBias_RussianInflectionBothWays(t *testing.T) {
	terms := topicTerms("как работает цикл Кальвина")
	if got := processBias("Кальвин и Кальвин и Кальвин.", terms); got >= 0 {
		t.Errorf("nominative in the sentence did not match the genitive query term (bias %.3f)", got)
	}
	terms = topicTerms("как работает цикл Кальвин")
	if got := processBias("Кальвина и Кальвина и Кальвина.", terms); got >= 0 {
		t.Errorf("genitive in the sentence did not match the nominative query term (bias %.3f)", got)
	}
	if got := processBias("Хлорофилл поглощает красный свет в тилакоидах.", terms); got != 0 {
		t.Errorf("unrelated sentence must not be adjusted (bias %.3f)", got)
	}
}

func TestSameStem(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"handshake", "handshakes", true},
		{"фотосинтез", "фотосинтеза", true},
		{"фотосинтеза", "фотосинтез", true},
		{"растений", "растениях", true},
		{"tls", "tls", true},
		{"server", "service", false},
		{"кот", "кто", false},
		{"cache", "cached", true},
		{"handshake", "hash", false},
	}
	for _, c := range cases {
		if got := sameStem(c.a, c.b); got != c.want {
			t.Errorf("sameStem(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// ragVectors gives every sentence the relevance it is assigned and an
// otherwise private axis, so pairwise similarity is rel_i*rel_j (never a
// near-duplicate) and cosine to the query is exactly rel.
func ragVectors(query string, rel map[string]float64) func(string) []float32 {
	axis := map[string]int{}
	for s := range rel {
		axis[s] = len(axis) + 1
	}
	dim := len(rel) + 1
	return func(s string) []float32 {
		v := make([]float32, dim)
		if s == query {
			v[0] = 1
			return v
		}
		r, ok := rel[s]
		if !ok {
			v[dim-1] = 1
			return v
		}
		v[0] = float32(r)
		v[axis[s]] = float32(math.Sqrt(1 - r*r))
		return v
	}
}

const (
	tlsQuery = "what happens during a TLS 1.3 handshake"

	// Meta/overview sentences: the e5 cosine ranks them first.
	tlsMeta1 = "When it comes to TLS 1.3 though, its handshake process is what has people buzzing."
	tlsMeta2 = "This article traces the TLS 1.3 handshake message by message and explains the security tradeoffs."
	tlsMeta3 = "In this guide, you'll learn exactly how the TLS 1.3 handshake works and when to use each mode."
	tlsMeta4 = "Few can explain what actually happens during the handshake and why it got faster."
	tlsOver1 = "A TLS handshake involves multiple steps between the client and the server."
	tlsOver2 = "The TLS 1.3 handshake is a handshake that TLS performs when a connection starts."

	// Mechanism sentences: lower cosine, they carry the expected points.
	tlsMech1 = "TLS 1.3 collapses this into a single round trip by sending the client's key share in the very first message."
	tlsMech2 = "The server sends its certificate chain, then signs a hash of the whole handshake with the certificate's private key."
	tlsMech3 = "Both sides compute the same shared secret via ECDHE, and derive the handshake keys with HKDF."
)

func tlsPool() (map[string]float64, string) {
	rel := map[string]float64{
		tlsMeta1: 0.93, tlsMeta2: 0.92, tlsMeta3: 0.91, tlsMeta4: 0.90,
		tlsOver1: 0.89, tlsOver2: 0.88,
		tlsMech1: 0.84, tlsMech2: 0.83, tlsMech3: 0.82,
	}
	page := strings.Join([]string{
		tlsMeta1, tlsMeta2, tlsMeta3, tlsMeta4, tlsOver1, tlsOver2, tlsMech1, tlsMech2, tlsMech3,
	}, " ")
	return rel, page
}

// A process query must put the mechanism sentences in the answer even though
// every meta/overview sentence has the higher cosine, and keep page talk out
// of the three-sentence answer.
// Mutation: embedding_answer.go:107 — replace
//
//	applyProcessBias(query, scoreSentences(sentences, queryVec, sentVecs))
//
// with scoreSentences(sentences, queryVec, sentVecs).
func TestBuildEmbeddingAnswer_ProcessQueryPrefersMechanism(t *testing.T) {
	rel, page := tlsPool()
	withFakeEmbedder(t, ragVectors(tlsQuery, rel))
	results := []SearxngResult{{Title: "TLS", URL: "https://tls.example/handshake"}}
	out := BuildEmbeddingAnswer(context.Background(), tlsQuery, results, map[string]string{results[0].URL: page})

	got := 0
	for _, f := range out.Facts[:embAnswerTopK] {
		switch f.Point {
		case tlsMech1, tlsMech2, tlsMech3:
			got++
		case tlsMeta1, tlsMeta2, tlsMeta3, tlsMeta4:
			t.Errorf("meta sentence in the answer: %q", f.Point)
		}
	}
	if got < 2 {
		t.Fatalf("want >=2 mechanism sentences in the 3-sentence answer, got %d; facts=%v", got, out.Facts)
	}
}

// The prior is gated: a definitional query over the very same pool keeps
// plain cosine order, so overview sentences still lead where they belong.
// Mutation: embedding_answer_process.go isProcessQuery — make it `return true`.
func TestBuildEmbeddingAnswer_NonProcessQueryKeepsCosineOrder(t *testing.T) {
	const q = "what is a TLS 1.3 handshake"
	rel, page := tlsPool()
	withFakeEmbedder(t, ragVectors(q, rel))
	results := []SearxngResult{{Title: "TLS", URL: "https://tls.example/handshake"}}
	out := BuildEmbeddingAnswer(context.Background(), q, results, map[string]string{results[0].URL: page})

	if len(out.Facts) == 0 || out.Facts[0].Point != tlsMeta1 {
		t.Fatalf("definitional query must keep cosine order (lead %q); facts=%v", tlsMeta1, out.Facts)
	}
}

// A mechanism sentence that repeats the topic words stays in the answer: the
// restatement penalty must not push it out of the top three when it leads on
// cosine by a small margin.
// Mutation: embedding_answer_process.go processBias — drop the
// `&& novel < processRestateNovelMax` condition.
func TestBuildEmbeddingAnswer_TopicBearingMechanismStaysInAnswer(t *testing.T) {
	const (
		q    = "how does the Calvin cycle work in photosynthesis"
		mech = "The Calvin cycle fixes carbon dioxide into sugar: each turn of the Calvin cycle uses ATP and NADPH from the light reactions."
		n1   = "Chloroplasts contain stacked membranes where pigments absorb sunlight during the day."
		n2   = "Plants lose water through small pores on the underside of their leaves."
		n3   = "Glucose produced in leaves is moved to roots and fruits for storage over winter."
		n4   = "Guard cells open and close the pores depending on humidity and light levels."
	)
	rel := map[string]float64{mech: 0.86, n1: 0.85, n2: 0.845, n3: 0.84, n4: 0.835}
	withFakeEmbedder(t, ragVectors(q, rel))
	page := strings.Join([]string{n1, n2, n3, n4, mech}, " ")
	results := []SearxngResult{{Title: "Calvin", URL: "https://bio.example/calvin"}}
	out := BuildEmbeddingAnswer(context.Background(), q, results, map[string]string{results[0].URL: page})

	for _, f := range out.Facts[:embAnswerTopK] {
		if f.Point == mech {
			return
		}
	}
	t.Fatalf("topic-bearing mechanism sentence left the 3-sentence answer; facts=%v", out.Facts)
}

type e5Fixture struct {
	Query string `json:"query"`
	Pool  []struct {
		Text  string  `json:"text"`
		Score float32 `json:"score"`
		Src   int     `json:"src"`
	} `json:"pool"`
	Gram [][]float64 `json:"gram"`
}

// gramVectors rebuilds unit vectors whose pairwise cosine is the recorded Gram
// matrix (Cholesky factor rows, with a tiny diagonal jitter for rounding).
func gramVectors(g [][]float64) [][]float32 {
	k := len(g)
	l := make([][]float64, k)
	for i := range l {
		l[i] = make([]float64, k)
		for j := 0; j <= i; j++ {
			sum := g[i][j]
			if i == j {
				sum += 1e-3
			}
			for m := 0; m < j; m++ {
				sum -= l[i][m] * l[j][m]
			}
			if i == j {
				l[i][j] = math.Sqrt(math.Max(sum, 1e-6))
			} else {
				l[i][j] = sum / l[j][j]
			}
		}
	}
	out := make([][]float32, k)
	for i := range l {
		var norm float64
		for _, x := range l[i] {
			norm += x * x
		}
		norm = math.Sqrt(norm)
		out[i] = make([]float32, k)
		for j, x := range l[i] {
			out[i][j] = float32(x / norm)
		}
	}
	return out
}

// Real recorded data: the 89-sentence pool of a live "what happens during a
// TLS 1.3 handshake" run with the e5 cosine scores the embed-server returned
// (testdata/process_tls_e5_pool.json; the pairwise cosine of the 48 best
// sentences is kept so MMR runs on the real similarity structure). Without the
// bias the 8 facts are overview and meta prose; with it, the sentences that
// state the certificate and key-derivation points reach the answer and the
// meta sentences do not. The key-share/one-round-trip sentence is NOT asserted:
// on this pool it ranks 13th after the bias and MMR still leaves it out.
// Mutation: embedding_answer.go:107 — drop applyProcessBias (same call site as
// the stub test above); here it fails on the "reach the answer" assertions.
func TestApplyProcessBias_RealE5TLSPool(t *testing.T) {
	raw, err := os.ReadFile("testdata/process_tls_e5_pool.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx e5Fixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	vecs := gramVectors(fx.Gram)
	build := func() []scoredSentence {
		s := make([]scoredSentence, len(fx.Pool))
		for i, p := range fx.Pool {
			s[i] = scoredSentence{sourceSentence: sourceSentence{text: p.Text, sourceIdx: p.Src}, score: p.Score}
			if i < len(vecs) {
				s[i].vec = vecs[i]
			}
		}
		return s
	}
	results := make([]SearxngResult, 8)
	for i := range results {
		results[i] = SearxngResult{URL: "https://tls.example/" + strconv.Itoa(i)}
	}
	facts := func(scored []scoredSentence) string {
		var b strings.Builder
		for _, f := range buildAnswerFromSentences(fx.Query, scored, results, embAnswerMaxSentences).Facts {
			b.WriteString(f.Point + "\n")
		}
		return b.String()
	}

	const (
		meta1 = "has people buzzing"
		meta2 = "This article traces the TLS 1.3 handshake"
		cert  = "Once the server sends the certificate, the client examines it"
		keys  = "compute the same **shared secret** via (EC)DHE, and derive handshake keys with HKDF"
	)
	before := facts(build())
	if !strings.Contains(before, meta1) || !strings.Contains(before, meta2) {
		t.Fatalf("fixture no longer reproduces the failure (meta sentences absent without the bias):\n%s", before)
	}
	after := facts(applyProcessBias(fx.Query, build()))
	for _, want := range []string{cert, keys} {
		if !strings.Contains(after, want) {
			t.Errorf("point sentence did not reach the answer: %q\n%s", want, after)
		}
		if strings.Contains(before, want) {
			t.Errorf("point sentence already in the answer without the bias (fixture is no evidence): %q", want)
		}
	}
	for _, bad := range []string{meta1, meta2} {
		if strings.Contains(after, bad) {
			t.Errorf("meta sentence still in the answer: %q\n%s", bad, after)
		}
	}
}
