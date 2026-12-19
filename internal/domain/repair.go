package domain

import "time"

// CatalogIdentityRepairManifest описывает вручную проверенный план слияния
// раздвоенных SKU и предварительной привязки алиасов.
type CatalogIdentityRepairManifest struct {
	Version        int                        `json:"version"`
	Merges         []CatalogIdentityMergeSpec `json:"merges"`
	PrebindAliases []CatalogPrebindAliasSpec  `json:"prebind_aliases,omitempty"`
}

// CatalogIdentityMergeSpec задаёт слияние одной поглощаемой записи в выжившую.
type CatalogIdentityMergeSpec struct {
	SurvivorID              string                        `json:"survivor_id"`
	AbsorbedID              string                        `json:"absorbed_id"`
	ConceptID               string                        `json:"concept_id"`
	HistoricalTitle         string                        `json:"historical_title,omitempty"`
	SurvivorHistoricalTitle string                        `json:"survivor_historical_title,omitempty"`
	StitchMemberships       []CatalogMembershipStitchSpec `json:"stitch_memberships,omitempty"`
	ResolveProviders        CatalogProviderResolution     `json:"resolve_providers,omitempty"`
}

// CatalogMembershipStitchSpec задаёт явную склейку двух периодов присутствия.
type CatalogMembershipStitchSpec struct {
	EarlierID                int64 `json:"earlier_id"`
	LaterID                  int64 `json:"later_id"`
	AllowGap                 bool  `json:"allow_gap,omitempty"`
	AllowDropLaterProvenance bool  `json:"allow_drop_later_provenance,omitempty"`
}

// CatalogProviderResolution позволяет явно выбрать источник ("survivor" или
// "absorbed") при конфликте оценок/языков.
type CatalogProviderResolution struct {
	Metacritic string `json:"metacritic,omitempty"`
	OpenCritic string `json:"opencritic,omitempty"`
	HLTB       string `json:"hltb,omitempty"`
	Languages  string `json:"languages,omitempty"`
}

// CatalogPrebindAliasSpec заранее привязывает ещё не встречавшийся product_id к
// существующей карточке (например, для подтверждённого переименования).
type CatalogPrebindAliasSpec struct {
	GameID          string `json:"game_id"`
	ProductID       string `json:"product_id"`
	ConceptID       string `json:"concept_id"`
	HistoricalTitle string `json:"historical_title,omitempty"`
}

// CatalogMembershipRecord — полная строка таблицы catalog_memberships.
type CatalogMembershipRecord struct {
	ID            int64
	GameID        string
	AddedOn       *time.Time
	RemovedOn     *time.Time
	FirstSeenAt   time.Time
	LastSeenAt    time.Time
	AddedOnSource string
	SourceURL     string
}

// MetacriticRecord объединяет поля и timestamp одной проверки Metacritic.
type MetacriticRecord struct {
	Score     *int64
	URL       *string
	UserScore *int64
	UserCount *int64
	CheckedAt *time.Time
}

// OpenCriticRecord объединяет поля и timestamp одной проверки OpenCritic.
type OpenCriticRecord struct {
	Score       *int64
	ID          *int64
	URL         *string
	PlayerScore *int64
	PlayerCount *int64
	CheckedAt   *time.Time
}

// HLTBRecord объединяет поля и timestamp одной проверки HowLongToBeat.
type HLTBRecord struct {
	MainExtra *int64
	Rating    *int64
	ID        *int64
	URL       *string
	CheckedAt *time.Time
}

// LanguagesRecord объединяет сырые JSON-поля языков и timestamp проверки.
// Различает NULL (не проверялось) и "[]" (проверялось, пусто).
type LanguagesRecord struct {
	SpokenRaw *string
	ScreenRaw *string
	CheckedAt *time.Time
}

// RepairSourceGenre — строка таблицы game_source_genres для слияния.
type RepairSourceGenre struct {
	Source   string
	Genre    string
	SourceID *int64
}

// RepairGameRecord — полный снимок одной игры для отчёта и планирования ремонта.
type RepairGameRecord struct {
	ID            string
	ConceptID     string
	Title         string
	TitleEn       string
	ReleaseYear   int
	Platforms     []string
	ImageURL      string
	StoreURL      string
	Active        bool
	Metacritic    MetacriticRecord
	OpenCritic    OpenCriticRecord
	HLTB          HLTBRecord
	Languages     LanguagesRecord
	Genres        []string
	SourceGenres  []RepairSourceGenre
	Memberships   []CatalogMembershipRecord
	Aliases       []CatalogProductAlias
	FavoriteCount int
}

// RepairInspectState — согласованный срез БД для отчёта или планирования ремонта.
type RepairInspectState struct {
	Games       map[string]RepairGameRecord
	Aliases     map[string]CatalogAliasBinding
	HasIdentity bool
}

// RepairConceptGroup описывает группу игр с одним concept_id в отчёте.
type RepairConceptGroup struct {
	ConceptID         string
	Games             []RepairGameRecord
	ProviderConflicts []string
}

// RepairReport — результат read-only анализа базы.
type RepairReport struct {
	Groups             []RepairConceptGroup
	MultiIntervalGames []RepairGameRecord
}

// RepairMembershipStitchPlan задаёт уже проверенную склейку двух строк
// catalog_memberships.
type RepairMembershipStitchPlan struct {
	KeepID         int64
	DeleteID       int64
	NewLastSeenAt  time.Time
	NewRemovedOn   *time.Time
	NewAddedOn     *time.Time
	NewAddedSource string
	NewSourceURL   string
}

// RepairMergeAction — проверенный атомарный шаг слияния двух записей games.
type RepairMergeAction struct {
	SurvivorID    string
	AbsorbedID    string
	ConceptID     string
	Title         string
	TitleEn       string
	ReleaseYear   int
	Platforms     []string
	ImageURL      string
	StoreURL      string
	Active        bool
	Metacritic    MetacriticRecord
	OpenCritic    OpenCriticRecord
	HLTB          HLTBRecord
	Languages     LanguagesRecord
	Genres        []string
	SourceGenres  []RepairSourceGenre
	Stitches      []RepairMembershipStitchPlan
	AbsorbedAlias CatalogAliasBinding
	SurvivorAlias CatalogAliasBinding
}

// RepairPrebindAction — проверенный шаг предварительной привязки алиаса.
type RepairPrebindAction struct {
	Alias         CatalogAliasBinding
	GameSelfAlias *CatalogAliasBinding
	ConceptID     string
}

// RepairExecutionPlan — полный проверенный план ремонта для транзакции SQLite.
type RepairExecutionPlan struct {
	Merges          []RepairMergeAction
	SkippedMerges   int
	Prebinds        []RepairPrebindAction
	SkippedPrebinds int
}

// RepairApplyResult — сводка выполненного ремонта.
type RepairApplyResult struct {
	AppliedMerges       int
	SkippedMerges       int
	AppliedPrebinds     int
	SkippedPrebinds     int
	StitchedMemberships int
	MovedFavorites      int64
}
