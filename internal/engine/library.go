package engine

// Persistent research library (issue #268): completed research sources are
// chunked, embedded and stored encrypted in the shared Redis — keyed by
// content, retrieved by query embedding. Recurring topics then resolve from
// local knowledge instead of re-hitting the network.
//
// Storage layout (plain go-redis — the shared cache instance carries no
// vector engine, and library scale is small enough for brute-force cosine):
//
//	gsl:c:{id}  — AES-256-GCM blob of chunk JSON {url,title,text,vec,ts}
//	gsl:idx     — ZSET id→unix-ts (expired members purged by score range,
//	              sampled-out survivors pruned lazily on read)
//
// Enabled iff both REDIS_URL (existing cache URL) and LIBRARY_ENC_KEY
// (base64, 32 bytes) are set — encryption at rest is a hard requirement of
// the feature: no key → no library, never plaintext fallback.

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"time"

	kitembed "github.com/anatolykoptev/go-kit/embed"
	"github.com/redis/go-redis/v9"
)

const (
	libraryKeyPrefix    = "gsl:c:"
	libraryIndexKey     = "gsl:idx"
	libraryChunkTTL     = 7 * 24 * time.Hour
	libraryChunksPerSrc = 4
	librarySearchTopK   = 6
	libraryScanMax      = 4000 // brute-force cosine budget per query
	librarySearchWait   = 800 * time.Millisecond
	libraryPersistWait  = 15 * time.Second
	libraryMinScore     = 0.80 // E5 cosine floor — below this, "hits" are noise
	libraryPersistMax   = 8    // only top-N sources are worth persisting
	libraryKeyBytes     = 32   // AES-256
	float32Size         = 4
	nonceSize           = 12
)

// libChunk is the stored unit — one embedded passage of a fetched source.
type libChunk struct {
	URL   string `json:"u"`
	Title string `json:"t"`
	Text  string `json:"x"`
	Vec   []byte `json:"v"` // float32 little-endian
	Query string `json:"q"`
	TS    int64  `json:"s"`
}

var libStore *libraryStore

type libraryStore struct {
	rdb *redis.Client
	gcm cipher.AEAD
}

// InitLibrary wires the store from env config. Called once at startup;
// silently disabled (feature off) when redis URL or key is absent/invalid.
func InitLibrary(redisURL, encKeyB64 string) {
	if redisURL == "" || encKeyB64 == "" {
		return
	}
	key, err := base64.StdEncoding.DecodeString(encKeyB64)
	if err != nil || len(key) != libraryKeyBytes {
		slog.Warn("library: LIBRARY_ENC_KEY must be base64 of 32 bytes — library disabled")
		return
	}
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		slog.Warn("library: bad REDIS_URL — library disabled", slog.Any("error", err))
		return
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		slog.Warn("library: cipher init failed — library disabled", slog.Any("error", err))
		return
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		slog.Warn("library: gcm init failed — library disabled", slog.Any("error", err))
		return
	}
	if libStore != nil {
		_ = libStore.rdb.Close() // re-init (e.g. tests) — release the old client
	}
	libStore = &libraryStore{rdb: redis.NewClient(opt), gcm: gcm}
}

func (l *libraryStore) encrypt(plain []byte) ([]byte, error) {
	nonce := make([]byte, nonceSize)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return l.gcm.Seal(nonce, nonce, plain, nil), nil
}

func (l *libraryStore) decrypt(blob []byte) ([]byte, error) {
	if len(blob) < nonceSize {
		return nil, errors.New("blob too short")
	}
	return l.gcm.Open(nil, blob[:nonceSize], blob[nonceSize:], nil)
}

func packVec(v []float32) []byte {
	b := make([]byte, float32Size*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[i*float32Size:], math.Float32bits(f))
	}
	return b
}

func unpackVec(b []byte) []float32 {
	v := make([]float32, len(b)/float32Size)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*float32Size:]))
	}
	return v
}

func chunkID(url string, idx int) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s#%d", url, idx)))
	return base64.RawURLEncoding.EncodeToString(h[:16])
}

// libraryPersist stores the top sources' cleaned content as embedded chunks.
// Runs async — the caller's ctx may already be done by the time we embed.
func libraryPersist(ctx context.Context, query string, results []SearxngResult, contents map[string]string) {
	if libStore == nil || !EmbedderAvailable() {
		return
	}
	stored := 0
	for i, r := range results {
		if i >= libraryPersistMax {
			break
		}
		stored += persistSource(ctx, query, r, contents[r.URL])
	}
	if stored > 0 {
		IncrResearchLibraryStored(stored)
	}
}

// persistSource chunks, embeds and stores one source's cleaned content.
// Returns the number of chunks written.
func persistSource(ctx context.Context, query string, r SearxngResult, content string) int {
	if len(content) < minSentenceLen {
		return 0
	}
	chunks := ChunkText(content, DefaultChunkerConfig())
	if len(chunks) > libraryChunksPerSrc {
		chunks = chunks[:libraryChunksPerSrc]
	}
	texts := make([]string, 0, len(chunks))
	for _, c := range chunks {
		texts = append(texts, kitembedPassage(c.Content))
	}
	vecs, err := EmbedBatch(ctx, texts)
	if err != nil {
		slog.Warn("library: embed failed — source skipped", slog.Any("error", err))
		return 0
	}
	stored := 0
	for j, c := range chunks {
		if j >= len(vecs) || vecs[j] == nil {
			continue
		}
		err := libStore.put(ctx, libChunk{
			URL: r.URL, Title: r.Title, Text: c.Content,
			Vec: packVec(vecs[j]), Query: query, TS: time.Now().Unix(),
		}, j)
		if err != nil {
			slog.Warn("library: store failed", slog.Any("error", err))
			continue
		}
		stored++
	}
	return stored
}

func kitembedPassage(s string) string { return kitembed.E5PassagePrefix + s }

func (l *libraryStore) put(ctx context.Context, ch libChunk, idx int) error {
	blob, err := json.Marshal(ch)
	if err != nil {
		return err
	}
	enc, err := l.encrypt(blob)
	if err != nil {
		return err
	}
	id := chunkID(ch.URL, idx)
	key := libraryKeyPrefix + id
	pipe := l.rdb.Pipeline()
	pipe.Set(ctx, key, enc, libraryChunkTTL)
	pipe.ZAdd(ctx, libraryIndexKey, redis.Z{Score: float64(ch.TS), Member: id})
	_, err = pipe.Exec(ctx)
	return err
}

// libHit is a scored stored chunk.
type libHit struct {
	score float32
	ch    libChunk
}

// scanIndex samples the chunk index, decrypts each blob, scores it against
// the query vector and prunes expired index members. Best-effort: nil on any
// Redis failure.
func (l *libraryStore) scanIndex(ctx context.Context, qv []float32) []libHit {
	// Purge expired members up front — dead ids would otherwise accumulate and
	// crowd live chunks out of the random sample.
	cutoff := strconv.FormatInt(time.Now().Add(-libraryChunkTTL).Unix(), 10)
	l.rdb.ZRemRangeByScore(ctx, libraryIndexKey, "-inf", cutoff)

	ids, err := l.rdb.ZRandMember(ctx, libraryIndexKey, libraryScanMax).Result()
	if err != nil || len(ids) == 0 {
		return nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = libraryKeyPrefix + id
	}
	blobs, err := l.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil
	}

	var hits []libHit
	var dead []any
	for i, raw := range blobs {
		if raw == nil {
			dead = append(dead, ids[i]) // expired chunk still indexed — prune
			continue
		}
		s, _ := raw.(string)
		plain, err := l.decrypt([]byte(s))
		if err != nil {
			continue
		}
		var ch libChunk
		if json.Unmarshal(plain, &ch) != nil {
			continue
		}
		sim := CosineSimilarity(qv, unpackVec(ch.Vec))
		if sim < libraryMinScore {
			continue // weak topicality — better no library leg than junk in fusion
		}
		hits = append(hits, libHit{score: sim, ch: ch})
	}
	if len(dead) > 0 {
		l.rdb.ZRem(context.WithoutCancel(ctx), libraryIndexKey, dead...)
	}
	return hits
}

// libraryLeg gates the library retrieval leg: skipped for time-bounded queries
// (stored chunks may be stale), empty queries and depth=fast (snippet-only
// callers must not receive stored passage bodies).
func libraryLeg(ctx context.Context, query string, opts PipelineOpts) []SearxngResult {
	if query == "" || opts.TimeRange != "" || opts.Depth == depthFast {
		return nil
	}
	return librarySearch(ctx, query)
}

// librarySearch embeds the query, scans the chunk index and returns the top
// cosine-similar passages as SearxngResult — merging into fusion exactly like
// a web leg would, so stored knowledge competes fairly with fresh results.
func librarySearch(ctx context.Context, query string) []SearxngResult {
	if libStore == nil || !EmbedderAvailable() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, librarySearchWait)
	defer cancel()

	vecs, err := EmbedBatch(ctx, []string{kitembed.E5QueryPrefix + query})
	if err != nil || len(vecs) == 0 || vecs[0] == nil {
		return nil
	}
	qv := vecs[0]

	hits := libStore.scanIndex(ctx, qv)
	sort.Slice(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	if len(hits) > librarySearchTopK {
		hits = hits[:librarySearchTopK]
	}
	out := make([]SearxngResult, 0, len(hits))
	for _, h := range hits {
		out = append(out, SearxngResult{
			Title:    h.ch.Title,
			URL:      h.ch.URL,
			Content:  h.ch.Text,
			Score:    float64(h.score),
			Metadata: map[string]string{"source": "library"},
		})
	}
	if len(out) > 0 {
		IncrResearchLibraryHits(len(out))
	}
	return out
}
