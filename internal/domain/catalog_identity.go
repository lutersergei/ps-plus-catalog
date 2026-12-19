package domain

import (
	"net/url"
	"sort"
	"strings"
)

// NormalizeConceptID принимает только положительное десятичное целое число и
// убирает ведущие нули. Некорректные значения возвращают пустую строку.
func NormalizeConceptID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return ""
		}
	}
	normalized := strings.TrimLeft(trimmed, "0")
	if normalized == "" {
		return ""
	}
	return normalized
}

// ExtractConceptID извлекает положительный десятичный concept_id только из
// HTTPS-URL вида https://store.playstation.com/[locale/]concept/<digits>.
// Query, fragment и завершающий слэш игнорируются; URL продуктов и чужие хосты
// отклоняются.
func ExtractConceptID(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	if !strings.EqualFold(parsed.Scheme, "https") || !strings.EqualFold(parsed.Hostname(), "store.playstation.com") {
		return ""
	}
	if parsed.User != nil {
		return ""
	}
	path := strings.Trim(parsed.Path, "/")
	if path == "" {
		return ""
	}
	segments := strings.Split(path, "/")
	switch len(segments) {
	case 2:
		if segments[0] != "concept" {
			return ""
		}
		return NormalizeConceptID(segments[1])
	case 3:
		if !isPlayStationLocaleSegment(segments[0]) || segments[1] != "concept" {
			return ""
		}
		return NormalizeConceptID(segments[2])
	default:
		return ""
	}
}

// isPlayStationLocaleSegment проверяет сегмент локали вроде "tr-tr", "en-us"
// или "en", не пропуская произвольные префиксы путей.
func isPlayStationLocaleSegment(segment string) bool {
	if len(segment) < 2 || len(segment) > 8 {
		return false
	}
	parts := strings.Split(segment, "-")
	if len(parts) > 2 {
		return false
	}
	for _, part := range parts {
		if len(part) < 2 || len(part) > 4 {
			return false
		}
		for i := 0; i < len(part); i++ {
			c := part[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
				return false
			}
		}
	}
	return true
}

// StrictListingTitle нормализует только пробелы и регистр, сохраняя "|",
// пунктуацию, названия изданий, суффиксы платформ и порядок слов.
func StrictListingTitle(title string) string {
	return strings.ToLower(strings.Join(strings.Fields(title), " "))
}

// ParsePlatforms разбирает сохранённую через запятую строку платформ.
func ParsePlatforms(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// MergePlatforms объединяет списки платформ в уникальный отсортированный срез.
func MergePlatforms(lists ...[]string) []string {
	seen := make(map[string]struct{})
	var merged []string
	for _, list := range lists {
		for _, item := range list {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" {
				continue
			}
			if _, exists := seen[trimmed]; exists {
				continue
			}
			seen[trimmed] = struct{}{}
			merged = append(merged, trimmed)
		}
	}
	sort.Strings(merged)
	return merged
}

// CatalogExistingGame содержит минимальное текущее состояние записи в БД,
// необходимое планировщику снимка каталога.
type CatalogExistingGame struct {
	ID        string
	Title     string
	TitleEn   string
	ConceptID string
	StoreURL  string
	Platforms []string
	Active    bool
}

// CatalogSnapshotState — текущее состояние игр и алиасов, загруженное в начале
// транзакции применения снимка каталога.
type CatalogSnapshotState struct {
	Games       map[string]CatalogExistingGame
	Aliases     map[string]string
	ActiveCount int
}

// CatalogAliasBinding связывает product_id внешнего фида с каноническим games.id.
type CatalogAliasBinding struct {
	ProductID       string
	GameID          string
	HistoricalTitle string
}

// CatalogSnapshotReview описывает неоднозначную замену, оставленную без
// автоматического слияния для ручной проверки.
type CatalogSnapshotReview struct {
	Reason          string
	ConceptID       string
	Title           string
	IncomingIDs     []string
	DisappearingIDs []string
}

// CatalogSnapshotPlan — результат чистого расчёта снимка каталога до записи в БД.
type CatalogSnapshotPlan struct {
	Upserts          []CatalogGame
	NewAliases       []CatalogAliasBinding
	PresentIDs       []string
	ReviewCandidates []CatalogSnapshotReview
}
