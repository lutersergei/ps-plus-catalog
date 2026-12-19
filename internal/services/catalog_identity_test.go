package services

import (
	"database/sql"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/lutersergei/ps-plus-catalog/internal/adapters/psstore"
	"github.com/lutersergei/ps-plus-catalog/internal/adapters/sqlite"
	"github.com/lutersergei/ps-plus-catalog/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestSyncService_CatalogIdentityFlipCyclePreservesHistoryAndFavorites(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "flip.db"))
	require.NoError(t, err)
	defer db.Close()
	repo := sqlite.NewRepository(db)

	skuPS5 := domain.CatalogGame{
		ID:        "EP4295-PPSA02776_00-SYBERIA4PS5000EU",
		ConceptID: "10001404",
		Title:     "Syberia - The World Before",
		TitleEn:   "Syberia - The World Before",
		Genres:    []string{"ADVENTURE"},
		Platforms: []string{"PS5"},
		StoreURL:  "https://store.playstation.com/tr-tr/concept/10001404",
	}
	skuPS4 := domain.CatalogGame{
		ID:        "EP4295-CUSA24449_00-SYBERIA4000000EU",
		ConceptID: "10001404",
		Title:     "Syberia - The World Before",
		TitleEn:   "Syberia - The World Before",
		Genres:    []string{"ADVENTURE", "PUZZLE"},
		Platforms: []string{"PS4"},
		StoreURL:  "https://store.playstation.com/ru-ua/concept/10001404/?src=test",
	}
	otherGame := domain.CatalogGame{
		ID:        "EP0001-PPSA00001_00-OTHERGAME0000000",
		ConceptID: "999999",
		Title:     "Other Game",
		TitleEn:   "Other Game",
		Platforms: []string{"PS5"},
		StoreURL:  "https://store.playstation.com/tr-tr/concept/999999",
	}

	day := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	runSnapshot := func(games []domain.CatalogGame, at time.Time) SyncReport {
		t.Helper()
		svc := NewSyncService(SyncDependencies{
			Repository:  repo,
			PlayStation: playStationStub{games: games},
			Now:         func() time.Time { return at },
		})
		report, runErr := svc.Run(ctx, SyncOptions{SkipScores: true})
		require.NoError(t, runErr)
		return report
	}

	// 1. Исходный снимок с PS5 SKU.
	runSnapshot([]domain.CatalogGame{skuPS5, otherGame}, day)

	// Фиксируем подтверждённую дату, HLTB и избранное пользователя.
	_, err = db.ExecContext(ctx, `
UPDATE catalog_memberships
SET added_on = '2025-03-18', added_on_source = 'announcement', source_url = 'https://blog.playstation.com/2025/03/syberia'
WHERE game_id = ? AND removed_on IS NULL`, skuPS5.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
UPDATE games SET hltb_main_extra = 50400, hltb_rating = 77 WHERE id = ?`, skuPS5.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
INSERT INTO users (id, google_subject, email, display_name) VALUES (1, 'sub-1', 'u@example.com', 'User');
INSERT INTO user_favorites (user_id, game_id) VALUES (1, ?);`, skuPS5.ID)
	require.NoError(t, err)

	var origMembershipID int64
	var origFirstSeen string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT id, first_seen_at FROM catalog_memberships WHERE game_id = ? AND removed_on IS NULL`,
		skuPS5.ID,
	).Scan(&origMembershipID, &origFirstSeen))

	// 2. Переключение PS5 -> PS4, затем оба порядка (A,B) и (B,A), затем B, затем A.
	steps := []struct {
		name  string
		games []domain.CatalogGame
		at    time.Time
		alias int
	}{
		{"флип PS5 -> PS4", []domain.CatalogGame{skuPS4, otherGame}, day.AddDate(0, 0, 1), 1},
		{"оба SKU одновременно (A, B)", []domain.CatalogGame{skuPS5, skuPS4, otherGame}, day.AddDate(0, 0, 2), 0},
		{"оба SKU одновременно (B, A)", []domain.CatalogGame{skuPS4, skuPS5, otherGame}, day.AddDate(0, 0, 3), 0},
		{"снова только PS4", []domain.CatalogGame{skuPS4, otherGame}, day.AddDate(0, 0, 4), 0},
		{"обратно только PS5", []domain.CatalogGame{skuPS5, otherGame}, day.AddDate(0, 0, 5), 0},
	}

	for _, step := range steps {
		report := runSnapshot(step.games, step.at)
		require.Equal(t, int64(0), report.Catalog.Added, step.name)
		require.Equal(t, int64(0), report.Catalog.Removed, step.name)
		require.Equal(t, int64(0), report.Catalog.Deactivated, step.name)
		require.Equal(t, step.alias, report.Catalog.AliasesCreated, step.name)
	}

	// Проверяем сохранение одной канонической записи, платформ, HLTB, избранного и периода.
	var gameCount, hltbRating int
	var platforms string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM games WHERE concept_id = '10001404'`).Scan(&gameCount))
	require.Equal(t, 1, gameCount)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT platforms, hltb_rating FROM games WHERE id = ?`, skuPS5.ID).Scan(&platforms, &hltbRating))
	require.Equal(t, "PS4, PS5", platforms)
	require.Equal(t, 77, hltbRating)

	var favCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_favorites WHERE user_id = 1 AND game_id = ?`, skuPS5.ID).Scan(&favCount))
	require.Equal(t, 1, favCount)

	var memID int64
	var firstSeen, addedOn, source, sourceURL string
	var removedOn sql.NullString
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT id, first_seen_at, date(added_on), added_on_source, source_url, removed_on
FROM catalog_memberships WHERE game_id = ?`, skuPS5.ID).Scan(&memID, &firstSeen, &addedOn, &source, &sourceURL, &removedOn))
	require.Equal(t, origMembershipID, memID)
	require.Equal(t, origFirstSeen, firstSeen)
	require.Equal(t, "2025-03-18", addedOn)
	require.Equal(t, "announcement", source)
	require.Equal(t, "https://blog.playstation.com/2025/03/syberia", sourceURL)
	require.False(t, removedOn.Valid)
}

func TestPlanCatalogSnapshot_EdgeCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		state           domain.CatalogSnapshotState
		incoming        []domain.CatalogGame
		wantErrContains string
		wantAliases     map[string]string
		wantPresent     []string
		wantReviewCount int
	}{
		{
			name: "разные издания одного conceptId (GRIS и GRIS | PS4 & PS5) остаются раздельными",
			state: domain.CatalogSnapshotState{
				Games: map[string]domain.CatalogExistingGame{
					"gris-ps4": {ID: "gris-ps4", Title: "GRIS", ConceptID: "234650", Active: true},
					"gris-gen": {ID: "gris-gen", Title: "GRIS | PS4 & PS5", ConceptID: "234650", Active: true},
				},
				Aliases:     map[string]string{"gris-ps4": "gris-ps4", "gris-gen": "gris-gen"},
				ActiveCount: 2,
			},
			incoming: []domain.CatalogGame{
				{ID: "gris-ps4", Title: "GRIS", ConceptID: "234650"},
				{ID: "gris-gen", Title: "GRIS | PS4 & PS5", ConceptID: "234650"},
			},
			wantPresent: []string{"gris-gen", "gris-ps4"},
		},
		{
			name: "переименование Fallout 76 -> Fallout 76 PS4 & PS5 не выводится автоматически",
			state: domain.CatalogSnapshotState{
				Games: map[string]domain.CatalogExistingGame{
					"f76-ps4": {ID: "f76-ps4", Title: "Fallout 76", ConceptID: "232248", Active: true},
				},
				Aliases:     map[string]string{"f76-ps4": "f76-ps4"},
				ActiveCount: 1,
			},
			incoming: []domain.CatalogGame{
				{ID: "f76-ps5", Title: "Fallout 76 PS4 & PS5", ConceptID: "232248"},
			},
			wantAliases: map[string]string{"f76-ps5": "f76-ps5"},
			wantPresent: []string{"f76-ps5"},
		},
		{
			name: "базовый World War Z остаётся активным, а Year 1 Edition не привязывается к Aftermath",
			state: domain.CatalogSnapshotState{
				Games: map[string]domain.CatalogExistingGame{
					"wwz-base":      {ID: "wwz-base", Title: "World War Z", ConceptID: "230658", Active: true},
					"wwz-aftermath": {ID: "wwz-aftermath", Title: "World War Z: Aftermath", ConceptID: "230658", Active: true},
				},
				Aliases:     map[string]string{"wwz-base": "wwz-base", "wwz-aftermath": "wwz-aftermath"},
				ActiveCount: 2,
			},
			incoming: []domain.CatalogGame{
				{ID: "wwz-base", Title: "World War Z", ConceptID: "230658"},
				{ID: "wwz-year1", Title: "World War Z: Year 1 Edition", ConceptID: "230658"},
			},
			wantAliases: map[string]string{"wwz-year1": "wwz-year1"},
			wantPresent: []string{"wwz-base", "wwz-year1"},
		},
		{
			name: "уже известный неактивный SKU возвращается сам, не перепривязываясь к активному дублю",
			state: domain.CatalogSnapshotState{
				Games: map[string]domain.CatalogExistingGame{
					"sku-a": {ID: "sku-a", Title: "Syberia", ConceptID: "10001404", Active: true},
					"sku-b": {ID: "sku-b", Title: "Syberia", ConceptID: "10001404", Active: false},
				},
				Aliases:     map[string]string{"sku-a": "sku-a", "sku-b": "sku-b"},
				ActiveCount: 1,
			},
			incoming: []domain.CatalogGame{
				{ID: "sku-b", Title: "Syberia", ConceptID: "10001404"},
			},
			wantPresent: []string{"sku-b"},
		},
		{
			name: "отсутствующий или противоречивый conceptId не позволяет вывести алиас",
			state: domain.CatalogSnapshotState{
				Games: map[string]domain.CatalogExistingGame{
					"sku-a": {ID: "sku-a", Title: "Syberia", ConceptID: "10001404", Active: true},
				},
				Aliases:     map[string]string{"sku-a": "sku-a"},
				ActiveCount: 1,
			},
			incoming: []domain.CatalogGame{
				{ID: "sku-b", Title: "Syberia", ConceptID: "10001404", StoreURL: "https://store.playstation.com/tr-tr/concept/999999"},
			},
			wantAliases: map[string]string{"sku-b": "sku-b"},
			wantPresent: []string{"sku-b"},
		},
		{
			name: "неоднозначная пара 2-к-1 остаётся без автослияния и попадает в review",
			state: domain.CatalogSnapshotState{
				Games: map[string]domain.CatalogExistingGame{
					"sku-a1": {ID: "sku-a1", Title: "Same Title", ConceptID: "555", Active: true},
					"sku-a2": {ID: "sku-a2", Title: "Same Title", ConceptID: "555", Active: true},
				},
				Aliases:     map[string]string{"sku-a1": "sku-a1", "sku-a2": "sku-a2"},
				ActiveCount: 2,
			},
			incoming: []domain.CatalogGame{
				{ID: "sku-b", Title: "Same Title", ConceptID: "555"},
			},
			wantAliases:     map[string]string{"sku-b": "sku-b"},
			wantPresent:     []string{"sku-b"},
			wantReviewCount: 1,
		},
		{
			name: "конфликт одновременных замапленных алиасов по concept_id откатывает снимок",
			state: domain.CatalogSnapshotState{
				Games: map[string]domain.CatalogExistingGame{
					"sku-a": {ID: "sku-a", Title: "Syberia", ConceptID: "10001404", Active: true},
				},
				Aliases:     map[string]string{"sku-a": "sku-a", "sku-b": "sku-a"},
				ActiveCount: 1,
			},
			incoming: []domain.CatalogGame{
				{ID: "sku-a", Title: "Syberia", ConceptID: "10001404"},
				{ID: "sku-b", Title: "Syberia", ConceptID: "227431"},
			},
			wantErrContains: "конфликт одновременных алиасов",
		},
		{
			name: "конфликт одновременных замапленных алиасов по названию откатывает снимок",
			state: domain.CatalogSnapshotState{
				Games: map[string]domain.CatalogExistingGame{
					"sku-a": {ID: "sku-a", Title: "Syberia", ConceptID: "10001404", Active: true},
				},
				Aliases:     map[string]string{"sku-a": "sku-a", "sku-b": "sku-a"},
				ActiveCount: 1,
			},
			incoming: []domain.CatalogGame{
				{ID: "sku-a", Title: "Syberia", ConceptID: "10001404"},
				{ID: "sku-b", Title: "Syberia Remastered", ConceptID: "10001404"},
			},
			wantErrContains: "конфликт одновременных алиасов",
		},
		{
			name: "дублирующийся сырой productId отклоняется",
			state: domain.CatalogSnapshotState{
				Games:   map[string]domain.CatalogExistingGame{},
				Aliases: map[string]string{},
			},
			incoming: []domain.CatalogGame{
				{ID: "dup", Title: "A", ConceptID: "1"},
				{ID: "dup", Title: "A", ConceptID: "1"},
			},
			wantErrContains: "дублирующийся productId",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			plan, err := planCatalogSnapshot(tt.incoming, tt.state, true)
			if tt.wantErrContains != "" {
				require.ErrorContains(t, err, tt.wantErrContains)
				return
			}
			require.NoError(t, err)
			require.ElementsMatch(t, tt.wantPresent, plan.PresentIDs)
			require.Len(t, plan.ReviewCandidates, tt.wantReviewCount)
			gotAliases := make(map[string]string, len(plan.NewAliases))
			for _, b := range plan.NewAliases {
				gotAliases[b.ProductID] = b.GameID
			}
			if tt.wantAliases == nil {
				require.Empty(t, gotAliases)
			} else {
				require.Equal(t, tt.wantAliases, gotAliases)
			}
		})
	}
}

func TestSyncService_RealAbsenceCreatesSeparatePeriods(t *testing.T) {
	t.Parallel()

	for _, gapDays := range []int{1, 3, 4} {
		t.Run("отсутствие на "+string(rune('0'+gapDays))+" дн. создаёт два периода", func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "absence.db"))
			require.NoError(t, err)
			defer db.Close()
			repo := sqlite.NewRepository(db)

			g1 := domain.CatalogGame{ID: "g1", ConceptID: "101", Title: "Game 1", StoreURL: "https://store.playstation.com/tr-tr/concept/101"}
			g2 := domain.CatalogGame{ID: "g2", ConceptID: "102", Title: "Game 2", StoreURL: "https://store.playstation.com/tr-tr/concept/102"}
			g3 := domain.CatalogGame{ID: "g3", ConceptID: "103", Title: "Game 3", StoreURL: "https://store.playstation.com/tr-tr/concept/103"}
			g4 := domain.CatalogGame{ID: "g4", ConceptID: "104", Title: "Game 4", StoreURL: "https://store.playstation.com/tr-tr/concept/104"}
			all := []domain.CatalogGame{g1, g2, g3, g4}
			withoutG1 := []domain.CatalogGame{g2, g3, g4}

			day0 := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
			run := func(games []domain.CatalogGame, at time.Time) {
				svc := NewSyncService(SyncDependencies{
					Repository:  repo,
					PlayStation: playStationStub{games: games},
					Now:         func() time.Time { return at },
				})
				_, runErr := svc.Run(ctx, SyncOptions{SkipScores: true})
				require.NoError(t, runErr)
			}

			run(all, day0)
			run(withoutG1, day0.AddDate(0, 0, 1))
			run(all, day0.AddDate(0, 0, 1+gapDays))

			var periodCount int
			require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_memberships WHERE game_id = 'g1'`).Scan(&periodCount))
			require.Equal(t, 2, periodCount)
		})
	}
}

func TestSyncService_ParserToPlannerContradictoryConceptNotReextracted(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "conflict.db"))
	require.NoError(t, err)
	defer db.Close()
	repo := sqlite.NewRepository(db)

	snapshots := []string{
		`[{"catalogKey":"S","count":2,"games":[
			{"conceptId":200,"productId":"sku-old","name":"Syberia","conceptUrl":"https://store.playstation.com/tr-tr/concept/200"},
			{"conceptId":999,"productId":"sku-other","name":"Other","conceptUrl":"https://store.playstation.com/tr-tr/concept/999"}
		]}]`,
		`[{"catalogKey":"S","count":2,"games":[
			{"conceptId":100,"productId":"sku-new","name":"Syberia","conceptUrl":"https://store.playstation.com/tr-tr/concept/200"},
			{"conceptId":999,"productId":"sku-other","name":"Other","conceptUrl":"https://store.playstation.com/tr-tr/concept/999"}
		]}]`,
	}
	step := 0
	client := &http.Client{Transport: syncRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := snapshots[step]
		step++
		return syncTestResponse(http.StatusOK, body), nil
	})}

	svc := NewSyncService(SyncDependencies{
		Repository:  repo,
		PlayStation: psstore.NewClient(client),
		Now:         func() time.Time { return time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC) },
	})
	_, err = svc.Run(ctx, SyncOptions{SkipScores: true})
	require.NoError(t, err)

	report, err := svc.Run(ctx, SyncOptions{SkipScores: true, AllowShrink: true})
	require.NoError(t, err)
	require.Equal(t, 0, report.Catalog.AliasesCreated)

	// Противоречивый sku-new не должен привязываться к sku-old и не должен
	// сохранять concept_id=200 из URL.
	var mappedTo string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT game_id FROM game_product_aliases WHERE product_id = 'sku-new'`).Scan(&mappedTo))
	require.Equal(t, "sku-new", mappedTo)
	var newConcept sql.NullString
	require.NoError(t, db.QueryRowContext(ctx, `SELECT concept_id FROM games WHERE id = 'sku-new'`).Scan(&newConcept))
	require.False(t, newConcept.Valid)
}

func TestSyncService_SingleMappedAliasConceptConflictRollsBack(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "single-alias-conflict.db"))
	require.NoError(t, err)
	defer db.Close()
	repo := sqlite.NewRepository(db)

	day := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	_, err = repo.ApplyCatalogSnapshot(ctx, []domain.CatalogGame{{
		ID:        "sku-a",
		ConceptID: "100",
		Title:     "Original Game",
		StoreURL:  "https://store.playstation.com/tr-tr/concept/100",
	}}, day)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO game_product_aliases (product_id, game_id) VALUES ('sku-b', 'sku-a')`)
	require.NoError(t, err)

	svc := NewSyncService(SyncDependencies{
		Repository: repo,
		PlayStation: playStationStub{games: []domain.CatalogGame{{
			ID:        "sku-b",
			ConceptID: "999",
			Title:     "Foreign Game",
			StoreURL:  "https://store.playstation.com/tr-tr/concept/999",
		}}},
		Now: func() time.Time { return day.AddDate(0, 0, 1) },
	})
	_, err = svc.Run(ctx, SyncOptions{SkipScores: true})
	require.ErrorContains(t, err, "конфликт concept_id")

	// Карточка sku-a не должна быть перезаписана чужими метаданными.
	var title, conceptID string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT title, concept_id FROM games WHERE id = 'sku-a'`).Scan(&title, &conceptID))
	require.Equal(t, "Original Game", title)
	require.Equal(t, "100", conceptID)

	// Противоречивое наблюдение (ConceptIDConflict=true) у замапленного алиаса
	// также должно отклоняться и не перезаписывать карточку.
	svcConflict := NewSyncService(SyncDependencies{
		Repository: repo,
		PlayStation: playStationStub{games: []domain.CatalogGame{{
			ID:                "sku-b",
			ConceptIDConflict: true,
			Title:             "Corrupted Foreign Game",
			StoreURL:          "https://store.playstation.com/tr-tr/concept/888",
		}}},
		Now: func() time.Time { return day.AddDate(0, 0, 2) },
	})
	_, err = svcConflict.Run(ctx, SyncOptions{SkipScores: true})
	require.ErrorContains(t, err, "противоречивый concept_id")
	require.NoError(t, db.QueryRowContext(ctx, `SELECT title, concept_id FROM games WHERE id = 'sku-a'`).Scan(&title, &conceptID))
	require.Equal(t, "Original Game", title)
	require.Equal(t, "100", conceptID)
}
