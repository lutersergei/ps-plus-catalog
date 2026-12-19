package scores

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/lutersergei/ps-plus-catalog/internal/domain"
)

const (
	hltbBase   = "https://howlongtobeat.com"
	hltbSearch = hltbBase + "/api/search/site"
)

type HLTBResult = domain.HLTBResult

// HLTBClient переиспользует токен поиска между играми одного запуска.
type HLTBClient struct {
	client *http.Client
	token  string
}

// NewHLTBClient создаёт сессию поверх http-клиента.
func NewHLTBClient(c *http.Client) *HLTBClient { return &HLTBClient{client: c} }

// Lookup ищет игру по названию и возвращает время Main+Sides и рейтинг.
// HLTB-поиск чувствителен к лишним словам (издания/платформы/подзаголовки дают
// пустую выдачу), поэтому пробуем несколько вариантов запроса от полного к ядру.
//
// found=false, если совпадений нет ни по одному варианту. Второй результат
// (conclusive) различает два вида промаха: true — HLTB вернул непустую выдачу,
// но нужной игры в ней нет (достоверно «нет на HLTB» — можно кэшировать); false —
// все варианты дали пустую выдачу (вероятен троттлинг — лучше перепроверить
// позже). При found=true conclusive тоже true.
func (s *HLTBClient) Lookup(ctx context.Context, title string) (res HLTBResult, found, conclusive bool, err error) {
	sawResults := false
	for _, terms := range hltbCandidates(title) {
		data, err := s.searchWithRetry(ctx, terms)
		if err != nil {
			return HLTBResult{}, false, false, err
		}
		if len(data) > 0 {
			sawResults = true
		}
		if g, ok := bestHLTB(data, title); ok {
			res := HLTBResult{MainExtraSeconds: g.CompPlus, Rating: g.ReviewScore, GameID: g.GameID}
			if g.GameID > 0 {
				res.PageURL = fmt.Sprintf("%s/game/%d", hltbBase, g.GameID)
			}
			return res, true, true, nil
		}
	}
	return HLTBResult{}, false, sawResults, nil
}

// searchWithRetry делает поиск, переполучая токен при протухании.
func (s *HLTBClient) searchWithRetry(ctx context.Context, terms []string) ([]hltbGame, error) {
	if s.token == "" {
		if err := s.init(ctx); err != nil {
			return nil, err
		}
	}
	data, err := s.search(ctx, terms)
	if err == errHLTBAuth {
		if err := s.init(ctx); err != nil {
			return nil, err
		}
		data, err = s.search(ctx, terms)
	}
	return data, err
}

var errHLTBAuth = fmt.Errorf("hltb: auth/handshake required")

func (s *HLTBClient) init(ctx context.Context) error {
	url := fmt.Sprintf("%s/init?t=%d", hltbSearch, time.Now().UnixMilli())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("hltb init: %w", err)
	}
	setHLTBHeaders(req)
	resp, err := doTrustedRequest(s.client, req, "howlongtobeat.com", "www.howlongtobeat.com")
	if err != nil {
		return fmt.Errorf("hltb init: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("hltb init: status %d", resp.StatusCode)
	}
	body, err := readLimited(resp.Body, maxJSONBytes)
	if err != nil {
		return fmt.Errorf("hltb init body: %w", err)
	}
	var v struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return fmt.Errorf("hltb init decode: %w", err)
	}
	if strings.TrimSpace(v.Token) == "" {
		return fmt.Errorf("hltb init: missing token")
	}
	s.token = v.Token
	return nil
}

// hltbGame — игра в ответе HLTB.
type hltbGame struct {
	GameID      int    `json:"game_id"`
	GameName    string `json:"game_name"`
	CompPlus    int    `json:"comp_plus"`
	ReviewScore int    `json:"review_score"`
}

func (s *HLTBClient) search(ctx context.Context, terms []string) ([]hltbGame, error) {
	payload := map[string]any{
		"searchType":  "games",
		"searchTerms": terms,
		"searchPage":  1,
		"size":        20,
		"searchOptions": map[string]any{
			"games": map[string]any{
				"userId": 0, "platform": "", "sortCategory": "popular", "rangeCategory": "main",
				"rangeTime": map[string]any{"min": nil, "max": nil},
				"gameplay":  map[string]any{"perspective": "", "flow": "", "genre": "", "difficulty": ""},
				"rangeYear": map[string]any{"min": "", "max": ""},
				"modifier":  "",
			},
			"users":  map[string]any{"sortCategory": "postcount"},
			"lists":  map[string]any{"sortCategory": "follows"},
			"filter": "", "sort": 0, "randomizer": 0,
		},
		"useCache": true,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("hltb payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hltbSearch, bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("hltb request: %w", err)
	}
	setHLTBHeaders(req)
	req.Header.Set("x-auth-token", s.token)

	resp, err := doTrustedRequest(s.client, req, "howlongtobeat.com", "www.howlongtobeat.com")
	if err != nil {
		return nil, fmt.Errorf("hltb search: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		s.token = "" // протух
		return nil, errHLTBAuth
	default:
		return nil, fmt.Errorf("hltb search: status %d", resp.StatusCode)
	}
	body, err := readLimited(resp.Body, maxJSONBytes)
	if err != nil {
		return nil, err
	}
	var r struct {
		Data []hltbGame `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("hltb parse: %w", err)
	}
	// При смене схемы не выдаём сбой источника за отсутствие игры.
	if r.Data == nil {
		return nil, fmt.Errorf("hltb search: missing data")
	}
	for _, game := range r.Data {
		if game.GameID <= 0 || game.GameName == "" {
			return nil, fmt.Errorf("hltb search: invalid game")
		}
	}
	return r.Data, nil
}

// bestHLTB выбирает совпадение консервативно: точное по нормализованному имени,
// иначе совпадение по набору значимых токенов (TitlesMatch — все токены более
// короткого названия должны быть в более длинном, односложные требуют точного
// совпадения). Прежняя проверка через strings.Contains ловила чужие игры на
// коротких названиях и сиквелах. Иначе — совпадения нет.
func bestHLTB(data []hltbGame, title string) (hltbGame, bool) {
	if len(data) == 0 {
		return hltbGame{}, false
	}
	want := NormalizeTitle(title)
	for _, g := range data {
		if NormalizeTitle(g.GameName) == want {
			return g, true
		}
	}
	for _, g := range data {
		if TitlesMatch(title, g.GameName) {
			return g, true
		}
	}
	return hltbGame{}, false
}

// hltbCandidates строит варианты поисковых слов от полного очищенного названия к
// ядру (первые 3, первые 2 слова) — HLTB на переусложнённый запрос даёт пусто.
// Чистка названия — общая matchClean (см. normalize.go).
func hltbCandidates(title string) [][]string {
	words := strings.Fields(matchClean(title))
	if len(words) == 0 {
		words = strings.Fields(title)
	}
	cands := [][]string{words}
	if len(words) > 3 {
		cands = append(cands, words[:3])
	}
	if len(words) > 2 {
		cands = append(cands, words[:2])
	}
	return cands
}

func setHLTBHeaders(req *http.Request) {
	req.Header.Set("User-Agent", "PS-Extra/1.0 (+https://games.slyuter.top/games/)")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", hltbBase)
	req.Header.Set("Referer", hltbBase+"/")
}
