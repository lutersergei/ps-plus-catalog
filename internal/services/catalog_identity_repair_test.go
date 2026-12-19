package services

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/lutersergei/ps-plus-catalog/internal/adapters/sqlite"
	"github.com/lutersergei/ps-plus-catalog/internal/domain"
	"github.com/stretchr/testify/require"
)

type staticAnnouncementSource struct {
	announcements []domain.CatalogAnnouncement
}

func (s staticAnnouncementSource) FetchAnnouncementIndex(context.Context, int) ([]domain.AnnouncementRef, error) {
	refs := make([]domain.AnnouncementRef, 0, len(s.announcements))
	for _, a := range s.announcements {
		refs = append(refs, domain.AnnouncementRef{URL: a.URL, LastModified: a.LastModified})
	}
	return refs, nil
}

func (s staticAnnouncementSource) FetchAnnouncement(_ context.Context, ref domain.AnnouncementRef) (domain.CatalogAnnouncement, error) {
	for _, a := range s.announcements {
		if a.URL == ref.URL {
			return a, nil
		}
	}
	return domain.CatalogAnnouncement{}, sql.ErrNoRows
}

func TestCatalogDateBackfill_ResolvesAliasAndHistoricalTitle(t *testing.T) {
	t.Parallel()

	manifestJSON := []byte(`{
  "version": 1,
  "entries": [
    {"game_id": "f76-old", "title": "Fallout 76", "added_on": "2022-06-23", "source_url": "https://blog.playstation.com/2022/05/16/all-new-ps-plus/"},
    {"game_id": "other-id", "title": "Other Verified", "added_on": "2023-01-17", "source_url": "https://blog.playstation.com/2023/01/11/ps-plus/"}
  ],
  "keep_null": [
    {"game_id": "null-id", "title": "Keep Null Game"}
  ]
}`)
	manifest, err := loadCatalogDateBackfill(manifestJSON)
	require.NoError(t, err)

	tests := []struct {
		name            string
		targets         []domain.CatalogDateTarget
		wantMatched     int
		wantKeepNull    int
		wantErrContains string
	}{
		{
			name: "переименованная игра сопоставляется по подтверждённому historical_title на алиасе",
			targets: []domain.CatalogDateTarget{{
				MembershipID: 1,
				GameID:       "f76-old",
				Title:        "Fallout 76 PS4 & PS5",
				TitleEn:      "Fallout 76 PS4 & PS5",
				Aliases: []domain.CatalogProductAlias{
					{ProductID: "f76-old", HistoricalTitle: "Fallout 76"},
					{ProductID: "f76-new"},
				},
				Initial: true,
			}},
			wantMatched: 1,
		},
		{
			name: "изменение названия без подтверждённого historical_title отклоняется",
			targets: []domain.CatalogDateTarget{{
				MembershipID: 1,
				GameID:       "f76-old",
				Title:        "Fallout 76 PS4 & PS5",
				TitleEn:      "Fallout 76 PS4 & PS5",
				Aliases:      []domain.CatalogProductAlias{{ProductID: "f76-old"}},
				Initial:      true,
			}},
			wantErrContains: "title changed",
		},
		{
			name: "конфликт между backfill entry и keep_null через алиасы отклоняется",
			targets: []domain.CatalogDateTarget{{
				MembershipID: 1,
				GameID:       "f76-old",
				Title:        "Fallout 76",
				TitleEn:      "Fallout 76",
				Aliases: []domain.CatalogProductAlias{
					{ProductID: "f76-old", HistoricalTitle: "Fallout 76"},
					{ProductID: "null-id", HistoricalTitle: "Keep Null Game"},
				},
				Initial: true,
			}},
			wantErrContains: "conflicts between backfill entry",
		},
		{
			name: "keep_null находится через алиас до фолбэка по имени",
			targets: []domain.CatalogDateTarget{{
				MembershipID: 2,
				GameID:       "canon-null",
				Title:        "Keep Null Game PS5",
				Aliases:      []domain.CatalogProductAlias{{ProductID: "null-id", HistoricalTitle: "Keep Null Game"}},
				Initial:      true,
			}},
			wantKeepNull: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res, matchErr := matchCatalogDateBackfillTargets(tt.targets, manifest)
			if tt.wantErrContains != "" {
				require.ErrorContains(t, matchErr, tt.wantErrContains)
				return
			}
			require.NoError(t, matchErr)
			require.Len(t, res.Matches, tt.wantMatched)
			require.Len(t, res.KeepNullIDs, tt.wantKeepNull)
		})
	}
}

func TestCatalogIdentityRepair_MergeStitchIdempotencyAndDateReconcile(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "repair.db")
	db, err := sqlite.Open(ctx, dbPath)
	require.NoError(t, err)
	defer db.Close()
	repo := sqlite.NewRepository(db)

	// Сеем реалистичное раздвоение:
	// - survivor (PS5) был в исходном снимке 2026-07-25 (verified 2022-06-23), закрыт 2026-12-19,
	//   имеет HLTB (50400/77) и избранное юзера 1 (2026-08-01).
	// - absorbed (PS4) активен с 2026-12-19 (observed), имеет Metacritic (80) и
	//   избранное юзера 1 (2026-12-19, более позднее) + юзера 2 (2026-12-19), плюс донорские жанры.
	_, err = db.ExecContext(ctx, `
INSERT INTO games (id, concept_id, title, title_en, release_year, platforms, store_url, active, hltb_main_extra, hltb_rating, hltb_id, hltb_url, hltb_checked_at)
VALUES ('sku-ps5', '234709', 'Werewolf: The Apocalypse - Earthblood', 'Werewolf: The Apocalypse - Earthblood', 2021, 'PS5',
        'https://store.playstation.com/tr-tr/concept/234709', 0, 36000, 56, 777, 'https://howlongtobeat.com/game/777', '2026-08-10 10:00:00');
INSERT INTO games (id, concept_id, title, title_en, release_year, platforms, store_url, active, metacritic_score, metacritic_url, mc_checked_at, spoken_langs, screen_langs, langs_checked_at)
VALUES ('sku-ps4', '234709', 'Werewolf: The Apocalypse - Earthblood', 'Werewolf: The Apocalypse - Earthblood', 2021, 'PS4',
        'https://store.playstation.com/tr-tr/concept/234709', 1, 54, 'https://www.metacritic.com/game/werewolf/', '2026-12-19 10:00:00', '["en"]', '["en","ru"]', '2026-12-19 10:00:00');
INSERT INTO game_product_aliases (product_id, game_id) VALUES ('sku-ps5', 'sku-ps5'), ('sku-ps4', 'sku-ps4');

INSERT INTO catalog_memberships (id, game_id, added_on, removed_on, first_seen_at, last_seen_at, added_on_source, source_url)
VALUES (10, 'sku-ps5', '2022-06-23', '2026-12-19', '2026-07-25T13:59:00Z', '2026-12-18T13:59:00Z', 'verified', 'https://blog.playstation.com/2022/05/16/all-new-ps-plus/'),
       (20, 'sku-ps4', '2026-12-19', NULL,         '2026-12-19T13:59:00Z', '2026-12-19T13:59:00Z', 'observed', NULL);

INSERT INTO users (id, google_subject, email, display_name) VALUES
  (1, 'sub-1', 'u1@example.com', 'U1'),
  (2, 'sub-2', 'u2@example.com', 'U2');
INSERT INTO user_favorites (user_id, game_id, created_at) VALUES
  (1, 'sku-ps5', '2026-08-01 10:00:00'),
  (1, 'sku-ps4', '2026-12-19 10:00:00'),
  (2, 'sku-ps4', '2026-12-19 11:00:00');

INSERT INTO game_genres (game_id, genre) VALUES ('sku-ps5', 'ACTION'), ('sku-ps4', 'RPG');
INSERT INTO game_source_genres (game_id, source, genre, source_genre_id) VALUES
  ('sku-ps5', 'psstore', 'ACTION', NULL),
  ('sku-ps4', 'psstore', 'ACTION', 42),
  ('sku-ps4', 'metacritic', 'Action RPG', NULL);
`)
	require.NoError(t, err)

	// 1. Read-only отчёт видит группу дублей.
	stateBefore, err := repo.InspectCatalogIdentities(ctx)
	require.NoError(t, err)
	reportBefore := BuildCatalogIdentityRepairReport(stateBefore)
	require.Len(t, reportBefore.Groups, 1)
	require.Equal(t, "234709", reportBefore.Groups[0].ConceptID)

	// 2. Применяем проверенный манифест ремонта.
	manifestRaw := []byte(`{
  "version": 1,
  "merges": [{
    "survivor_id": "sku-ps5",
    "absorbed_id": "sku-ps4",
    "concept_id": "234709",
    "stitch_memberships": [{"earlier_id": 10, "later_id": 20}]
  }]
}`)
	manifest, err := ParseCatalogIdentityRepairManifest(manifestRaw)
	require.NoError(t, err)

	res, err := repo.ApplyCatalogIdentityRepair(ctx, func(state domain.RepairInspectState) (domain.RepairExecutionPlan, error) {
		return PlanCatalogIdentityRepair(manifest, state)
	})
	require.NoError(t, err)
	require.Equal(t, 1, res.AppliedMerges)
	require.Equal(t, 0, res.SkippedMerges)
	require.Equal(t, 1, res.StitchedMemberships)

	// Проверяем итог в БД: одна активная запись, слитые платформы, оба источника оценок,
	// оба избранных (с ранним created_at у user 1), жанры с сохранением source_genre_id=42,
	// один открытый период #10 с исходным first_seen_at и verified-датой.
	var active int
	var platforms, spoken, screen string
	var mcScore, hltbRating int
	var avgScore float64
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT active, platforms, metacritic_score, hltb_rating, spoken_langs, screen_langs, average_score
FROM games WHERE id = 'sku-ps5'`).Scan(&active, &platforms, &mcScore, &hltbRating, &spoken, &screen, &avgScore))
	require.Equal(t, 1, active)
	require.Equal(t, "PS4, PS5", platforms)
	require.Equal(t, 54, mcScore)
	require.Equal(t, 56, hltbRating)
	require.Equal(t, `["en"]`, spoken)
	require.Equal(t, `["en","ru"]`, screen)
	require.InDelta(t, 55.0, avgScore, 0.01)

	var fav1Created string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT created_at FROM user_favorites WHERE user_id = 1 AND game_id = 'sku-ps5'`).Scan(&fav1Created))
	require.Contains(t, fav1Created, "2026-08-01")

	var favCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_favorites WHERE game_id = 'sku-ps5'`).Scan(&favCount))
	require.Equal(t, 2, favCount)

	var sourceGenreID int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT source_genre_id FROM game_source_genres WHERE game_id = 'sku-ps5' AND source = 'psstore' AND genre = 'ACTION'`).Scan(&sourceGenreID))
	require.Equal(t, int64(42), sourceGenreID)

	var memCount int
	var memAdded, memSource, memFirstSeen string
	var memRemoved sql.NullString
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_memberships WHERE game_id = 'sku-ps5'`).Scan(&memCount))
	require.Equal(t, 1, memCount)
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT date(added_on), added_on_source, first_seen_at, removed_on
FROM catalog_memberships WHERE id = 10`).Scan(&memAdded, &memSource, &memFirstSeen, &memRemoved))
	require.Equal(t, "2022-06-23", memAdded)
	require.Equal(t, "verified", memSource)
	require.Contains(t, memFirstSeen, "2026-07-25")
	require.False(t, memRemoved.Valid)

	// 3. Повторное применение того же манифеста - чистый no-op.
	res2, err := repo.ApplyCatalogIdentityRepair(ctx, func(state domain.RepairInspectState) (domain.RepairExecutionPlan, error) {
		return PlanCatalogIdentityRepair(manifest, state)
	})
	require.NoError(t, err)
	require.Equal(t, 0, res2.AppliedMerges)
	require.Equal(t, 1, res2.SkippedMerges)

	// 4. Два прогона сверки дат подряд не ломают ремонт; второй прогон меняет 0 строк.
	backfill := []byte(`{
  "version": 1,
  "entries": [
    {"game_id": "sku-ps5", "title": "Werewolf: The Apocalypse - Earthblood", "added_on": "2022-06-23", "source_url": "https://blog.playstation.com/2022/05/16/all-new-ps-plus/"}
  ],
  "keep_null": []
}`)
	dateSvc, err := NewCatalogDateService(CatalogDateDependencies{
		Repository:    repo,
		Source:        staticAnnouncementSource{},
		BackfillJSON:  backfill,
		ParserVersion: 1,
		Sleep:         func(context.Context, time.Duration) error { return nil },
	})
	require.NoError(t, err)
	stats1, err := dateSvc.Sync(ctx, false, 2026)
	require.NoError(t, err)
	require.Equal(t, 1, stats1.Verified)
	stats2, err := dateSvc.Sync(ctx, false, 2026)
	require.NoError(t, err)
	require.Equal(t, int64(0), stats2.Updated)
}

func TestCatalogIdentityRepair_RejectsInvalidPreconditionsAndRollsBack(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "rollback.db"))
	require.NoError(t, err)
	defer db.Close()
	repo := sqlite.NewRepository(db)

	_, err = db.ExecContext(ctx, `
INSERT INTO games (id, concept_id, title, store_url, active, hltb_id, hltb_rating)
VALUES ('a', '100', 'Game', 'https://store.playstation.com/tr-tr/concept/100', 0, 11, 70),
       ('b', '100', 'Game', 'https://store.playstation.com/tr-tr/concept/100', 1, 22, 80);
INSERT INTO game_product_aliases (product_id, game_id) VALUES ('a', 'a'), ('b', 'b');
INSERT INTO catalog_memberships (id, game_id, added_on, removed_on, first_seen_at, last_seen_at, added_on_source)
VALUES (1, 'a', '2025-01-01', '2026-12-10', '2026-07-25T10:00:00Z', '2026-12-09T10:00:00Z', 'announcement'),
       (2, 'b', '2026-12-15', NULL,         '2026-12-15T10:00:00Z', '2026-12-15T10:00:00Z', 'observed');
`)
	require.NoError(t, err)

	tests := []struct {
		name            string
		manifestJSON    string
		wantErrContains string
	}{
		{
			name: "разрыв дат без allow_gap отклоняется",
			manifestJSON: `{
				"version": 1,
				"merges": [{
					"survivor_id": "a", "absorbed_id": "b", "concept_id": "100",
					"stitch_memberships": [{"earlier_id": 1, "later_id": 2}],
					"resolve_providers": {"hltb": "survivor"}
				}]
			}`,
			wantErrContains: "allow_gap",
		},
		{
			name: "конфликт hltb_id без resolve_providers отклоняется",
			manifestJSON: `{
				"version": 1,
				"merges": [{
					"survivor_id": "a", "absorbed_id": "b", "concept_id": "100",
					"stitch_memberships": [{"earlier_id": 1, "later_id": 2, "allow_gap": true}]
				}]
			}`,
			wantErrContains: "разные hltb_id",
		},
		{
			name: "неверный concept_id в манифесте отклоняется",
			manifestJSON: `{
				"version": 1,
				"merges": [{
					"survivor_id": "a", "absorbed_id": "b", "concept_id": "999",
					"resolve_providers": {"hltb": "survivor"}
				}]
			}`,
			wantErrContains: "concept_id",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manifest, parseErr := ParseCatalogIdentityRepairManifest([]byte(tt.manifestJSON))
			require.NoError(t, parseErr)
			_, applyErr := repo.ApplyCatalogIdentityRepair(ctx, func(state domain.RepairInspectState) (domain.RepairExecutionPlan, error) {
				return PlanCatalogIdentityRepair(manifest, state)
			})
			require.ErrorContains(t, applyErr, tt.wantErrContains)

			// Откат гарантирует, что обе исходные записи остались нетронутыми.
			var count int
			require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM games`).Scan(&count))
			require.Equal(t, 2, count)
		})
	}
}

func TestCatalogIdentityRepair_RenameCycleRepairSyncAndSyncDates(t *testing.T) {
	t.Parallel()

	backfill := []byte(`{
  "version": 1,
  "entries": [
    {"game_id": "f76-cusa", "title": "Fallout 76", "added_on": "2022-06-23", "source_url": "https://blog.playstation.com/2022/05/16/all-new-ps-plus/"}
  ],
  "keep_null": []
}`)

	t.Run("слияние неактивной Fallout 76 с активной Fallout 76 PS4 & PS5 сохраняет historical_title для sync-dates", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "rename-merge.db"))
		require.NoError(t, err)
		defer db.Close()
		repo := sqlite.NewRepository(db)

		_, err = db.ExecContext(ctx, `
INSERT INTO games (id, concept_id, title, title_en, platforms, store_url, active)
VALUES ('f76-cusa', '232248', 'Fallout 76', 'Fallout 76', 'PS4', 'https://store.playstation.com/tr-tr/concept/232248', 0),
       ('f76-ppsa', '232248', 'Fallout 76 PS4 & PS5', 'Fallout 76 PS4 & PS5', 'PS4, PS5', 'https://store.playstation.com/tr-tr/concept/232248', 1);
INSERT INTO game_product_aliases (product_id, game_id) VALUES ('f76-cusa', 'f76-cusa'), ('f76-ppsa', 'f76-ppsa');
INSERT INTO catalog_memberships (id, game_id, added_on, removed_on, first_seen_at, last_seen_at, added_on_source, source_url)
VALUES (1, 'f76-cusa', '2022-06-23', '2026-12-19', '2026-07-25T10:00:00Z', '2026-12-18T10:00:00Z', 'verified', 'https://blog.playstation.com/2022/05/16/all-new-ps-plus/'),
       (2, 'f76-ppsa', '2026-12-19', NULL,         '2026-12-19T10:00:00Z', '2026-12-19T10:00:00Z', 'observed', NULL);
`)
		require.NoError(t, err)

		manifest, err := ParseCatalogIdentityRepairManifest([]byte(`{
  "version": 1,
  "merges": [{
    "survivor_id": "f76-cusa",
    "absorbed_id": "f76-ppsa",
    "concept_id": "232248",
    "stitch_memberships": [{"earlier_id": 1, "later_id": 2}]
  }]
}`))
		require.NoError(t, err)

		_, err = repo.ApplyCatalogIdentityRepair(ctx, func(state domain.RepairInspectState) (domain.RepairExecutionPlan, error) {
			return PlanCatalogIdentityRepair(manifest, state)
		})
		require.NoError(t, err)

		// Следующий sync с новым SKU и новым названием не сбрасывает дату.
		syncSvc := NewSyncService(SyncDependencies{
			Repository: repo,
			PlayStation: playStationStub{games: []domain.CatalogGame{{
				ID:        "f76-ppsa",
				ConceptID: "232248",
				Title:     "Fallout 76 PS4 & PS5",
				TitleEn:   "Fallout 76 PS4 & PS5",
				Platforms: []string{"PS4", "PS5"},
				StoreURL:  "https://store.playstation.com/tr-tr/concept/232248",
			}}},
			Now: func() time.Time { return time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC) },
		})
		_, err = syncSvc.Run(ctx, SyncOptions{SkipScores: true})
		require.NoError(t, err)

		// Последующий sync-dates проходит без ошибки title changed и подтверждает дату.
		dateSvc, err := NewCatalogDateService(CatalogDateDependencies{
			Repository:    repo,
			Source:        staticAnnouncementSource{},
			BackfillJSON:  backfill,
			ParserVersion: 1,
			Sleep:         func(context.Context, time.Duration) error { return nil },
		})
		require.NoError(t, err)
		stats, err := dateSvc.Sync(ctx, false, 2026)
		require.NoError(t, err)
		require.Equal(t, 1, stats.Verified)
	})

	t.Run("слияние при активной старой Fallout 76 и неактивной Fallout 76 PS4 & PS5 выдерживает последующий флип и sync-dates", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "rename-active-old.db"))
		require.NoError(t, err)
		defer db.Close()
		repo := sqlite.NewRepository(db)

		_, err = db.ExecContext(ctx, `
INSERT INTO games (id, concept_id, title, title_en, platforms, store_url, active)
VALUES ('f76-cusa', '232248', 'Fallout 76', 'Fallout 76', 'PS4', 'https://store.playstation.com/tr-tr/concept/232248', 1),
       ('f76-ppsa', '232248', 'Fallout 76 PS4 & PS5', 'Fallout 76 PS4 & PS5', 'PS4, PS5', 'https://store.playstation.com/tr-tr/concept/232248', 0);
INSERT INTO game_product_aliases (product_id, game_id) VALUES ('f76-cusa', 'f76-cusa'), ('f76-ppsa', 'f76-ppsa');
INSERT INTO catalog_memberships (id, game_id, added_on, removed_on, first_seen_at, last_seen_at, added_on_source, source_url)
VALUES (1, 'f76-cusa', '2022-06-23', '2026-12-18', '2026-07-25T10:00:00Z', '2026-12-17T10:00:00Z', 'verified', 'https://blog.playstation.com/2022/05/16/all-new-ps-plus/'),
       (2, 'f76-ppsa', '2026-12-18', '2026-12-19', '2026-12-18T10:00:00Z', '2026-12-18T10:00:00Z', 'observed', NULL),
       (3, 'f76-cusa', '2026-12-19', NULL,         '2026-12-19T10:00:00Z', '2026-12-19T10:00:00Z', 'observed', NULL);
`)
		require.NoError(t, err)

		manifest, err := ParseCatalogIdentityRepairManifest([]byte(`{
  "version": 1,
  "merges": [{
    "survivor_id": "f76-cusa",
    "absorbed_id": "f76-ppsa",
    "concept_id": "232248",
    "stitch_memberships": [
      {"earlier_id": 1, "later_id": 2},
      {"earlier_id": 1, "later_id": 3}
    ]
  }]
}`))
		require.NoError(t, err)

		_, err = repo.ApplyCatalogIdentityRepair(ctx, func(state domain.RepairInspectState) (domain.RepairExecutionPlan, error) {
			return PlanCatalogIdentityRepair(manifest, state)
		})
		require.NoError(t, err)

		// На следующий день Sony переключает на PPSA с новым названием.
		syncSvc := NewSyncService(SyncDependencies{
			Repository: repo,
			PlayStation: playStationStub{games: []domain.CatalogGame{{
				ID:        "f76-ppsa",
				ConceptID: "232248",
				Title:     "Fallout 76 PS4 & PS5",
				TitleEn:   "Fallout 76 PS4 & PS5",
				Platforms: []string{"PS4", "PS5"},
				StoreURL:  "https://store.playstation.com/tr-tr/concept/232248",
			}}},
			Now: func() time.Time { return time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC) },
		})
		_, err = syncSvc.Run(ctx, SyncOptions{SkipScores: true})
		require.NoError(t, err)

		dateSvc, err := NewCatalogDateService(CatalogDateDependencies{
			Repository:    repo,
			Source:        staticAnnouncementSource{},
			BackfillJSON:  backfill,
			ParserVersion: 1,
			Sleep:         func(context.Context, time.Duration) error { return nil },
		})
		require.NoError(t, err)
		stats, err := dateSvc.Sync(ctx, false, 2026)
		require.NoError(t, err)
		require.Equal(t, 1, stats.Verified)
	})

	t.Run("prebind нового SKU с historical_title выдерживает переименование на sync и sync-dates", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "rename-prebind.db"))
		require.NoError(t, err)
		defer db.Close()
		repo := sqlite.NewRepository(db)

		_, err = db.ExecContext(ctx, `
INSERT INTO games (id, concept_id, title, title_en, platforms, store_url, active)
VALUES ('f76-cusa', '232248', 'Fallout 76', 'Fallout 76', 'PS4', 'https://store.playstation.com/tr-tr/concept/232248', 1);
INSERT INTO game_product_aliases (product_id, game_id) VALUES ('f76-cusa', 'f76-cusa');
INSERT INTO catalog_memberships (id, game_id, added_on, removed_on, first_seen_at, last_seen_at, added_on_source, source_url)
VALUES (1, 'f76-cusa', '2022-06-23', NULL, '2026-07-25T10:00:00Z', '2026-12-18T10:00:00Z', 'verified', 'https://blog.playstation.com/2022/05/16/all-new-ps-plus/');
`)
		require.NoError(t, err)

		manifest, err := ParseCatalogIdentityRepairManifest([]byte(`{
  "version": 1,
  "merges": [],
  "prebind_aliases": [{
    "game_id": "f76-cusa",
    "product_id": "f76-ppsa",
    "concept_id": "232248",
    "historical_title": "Fallout 76"
  }]
}`))
		require.NoError(t, err)

		res, err := repo.ApplyCatalogIdentityRepair(ctx, func(state domain.RepairInspectState) (domain.RepairExecutionPlan, error) {
			return PlanCatalogIdentityRepair(manifest, state)
		})
		require.NoError(t, err)
		require.Equal(t, 1, res.AppliedPrebinds)

		syncSvc := NewSyncService(SyncDependencies{
			Repository: repo,
			PlayStation: playStationStub{games: []domain.CatalogGame{{
				ID:        "f76-ppsa",
				ConceptID: "232248",
				Title:     "Fallout 76 PS4 & PS5",
				TitleEn:   "Fallout 76 PS4 & PS5",
				Platforms: []string{"PS4", "PS5"},
				StoreURL:  "https://store.playstation.com/tr-tr/concept/232248",
			}}},
			Now: func() time.Time { return time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC) },
		})
		report, err := syncSvc.Run(ctx, SyncOptions{SkipScores: true})
		require.NoError(t, err)
		require.Equal(t, int64(0), report.Catalog.Added)
		require.Equal(t, int64(0), report.Catalog.Removed)

		dateSvc, err := NewCatalogDateService(CatalogDateDependencies{
			Repository:    repo,
			Source:        staticAnnouncementSource{},
			BackfillJSON:  backfill,
			ParserVersion: 1,
			Sleep:         func(context.Context, time.Duration) error { return nil },
		})
		require.NoError(t, err)
		stats, err := dateSvc.Sync(ctx, false, 2026)
		require.NoError(t, err)
		require.Equal(t, 1, stats.Verified)
	})
}

func TestPlanCatalogIdentityRepair_IntegrityGuards(t *testing.T) {
	t.Parallel()

	t1 := time.Date(2026, 7, 25, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC)
	t4 := time.Date(2026, 10, 10, 10, 0, 0, 0, time.UTC)
	d2 := time.Date(2026, 8, 11, 0, 0, 0, 0, time.UTC)
	d3 := time.Date(2026, 9, 11, 0, 0, 0, 0, time.UTC)
	d4 := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)

	intPtr := func(v int64) *int64 { return &v }
	strPtr := func(v string) *string { return &v }

	tests := []struct {
		name            string
		state           domain.RepairInspectState
		manifest        domain.CatalogIdentityRepairManifest
		wantErrContains string
	}{
		{
			name: "склейка несоседних периодов A -> C поверх промежуточного B отклоняется",
			state: domain.RepairInspectState{
				HasIdentity: true,
				Games: map[string]domain.RepairGameRecord{
					"a": {
						ID: "a", ConceptID: "100", Title: "Game",
						Memberships: []domain.CatalogMembershipRecord{
							{ID: 1, GameID: "a", FirstSeenAt: t1, LastSeenAt: t2, RemovedOn: &d2, AddedOnSource: "observed"},
							{ID: 2, GameID: "a", FirstSeenAt: t3, LastSeenAt: t3, RemovedOn: &d3, AddedOnSource: "observed"},
						},
					},
					"b": {
						ID: "b", ConceptID: "100", Title: "Game", Active: true,
						Memberships: []domain.CatalogMembershipRecord{
							{ID: 3, GameID: "b", FirstSeenAt: t4, LastSeenAt: t4, RemovedOn: nil, AddedOnSource: "observed"},
						},
					},
				},
				Aliases: map[string]domain.CatalogAliasBinding{
					"a": {ProductID: "a", GameID: "a"},
					"b": {ProductID: "b", GameID: "b"},
				},
			},
			manifest: domain.CatalogIdentityRepairManifest{
				Version: 1,
				Merges: []domain.CatalogIdentityMergeSpec{{
					SurvivorID: "a", AbsorbedID: "b", ConceptID: "100",
					StitchMemberships: []domain.CatalogMembershipStitchSpec{{EarlierID: 1, LaterID: 3, AllowGap: true}},
				}},
			},
			wantErrContains: "перекрывает промежуточный период 2",
		},
		{
			name: "два закрытых периода с совпадающим единственным timestamp отклоняются",
			state: domain.RepairInspectState{
				HasIdentity: true,
				Games: map[string]domain.RepairGameRecord{
					"a": {
						ID: "a", ConceptID: "100", Title: "Game",
						Memberships: []domain.CatalogMembershipRecord{
							{ID: 1, GameID: "a", FirstSeenAt: t1, LastSeenAt: t1, RemovedOn: &d2},
						},
					},
					"b": {
						ID: "b", ConceptID: "100", Title: "Game",
						Memberships: []domain.CatalogMembershipRecord{
							{ID: 2, GameID: "b", FirstSeenAt: t1, LastSeenAt: t1, RemovedOn: &d2},
						},
					},
				},
				Aliases: map[string]domain.CatalogAliasBinding{
					"a": {ProductID: "a", GameID: "a"},
					"b": {ProductID: "b", GameID: "b"},
				},
			},
			manifest: domain.CatalogIdentityRepairManifest{
				Version: 1,
				Merges:  []domain.CatalogIdentityMergeSpec{{SurvivorID: "a", AbsorbedID: "b", ConceptID: "100"}},
			},
			wantErrContains: "пересекающиеся периоды",
		},
		{
			name: "потеря доверенного announcement у позднего периода без флага отклоняется",
			state: domain.RepairInspectState{
				HasIdentity: true,
				Games: map[string]domain.RepairGameRecord{
					"a": {
						ID: "a", ConceptID: "100", Title: "Game",
						Memberships: []domain.CatalogMembershipRecord{
							{ID: 1, GameID: "a", FirstSeenAt: t1, LastSeenAt: t2, RemovedOn: &d3, AddedOnSource: "observed"},
						},
					},
					"b": {
						ID: "b", ConceptID: "100", Title: "Game", Active: true,
						Memberships: []domain.CatalogMembershipRecord{
							{ID: 2, GameID: "b", FirstSeenAt: d3, LastSeenAt: t4, AddedOn: &d4, AddedOnSource: "announcement", SourceURL: "https://blog.playstation.com/post"},
						},
					},
				},
				Aliases: map[string]domain.CatalogAliasBinding{
					"a": {ProductID: "a", GameID: "a"},
					"b": {ProductID: "b", GameID: "b"},
				},
			},
			manifest: domain.CatalogIdentityRepairManifest{
				Version: 1,
				Merges: []domain.CatalogIdentityMergeSpec{{
					SurvivorID: "a", AbsorbedID: "b", ConceptID: "100",
					StitchMemberships: []domain.CatalogMembershipStitchSpec{{EarlierID: 1, LaterID: 2}},
				}},
			},
			wantErrContains: "allow_drop_later_provenance",
		},
		{
			name: "два prebind на игру без concept_id с конфликтующими concept_id отклоняются",
			state: domain.RepairInspectState{
				HasIdentity: true,
				Games: map[string]domain.RepairGameRecord{
					"a": {ID: "a", Title: "Game"},
				},
				Aliases: map[string]domain.CatalogAliasBinding{
					"a": {ProductID: "a", GameID: "a"},
				},
			},
			manifest: domain.CatalogIdentityRepairManifest{
				Version: 1,
				PrebindAliases: []domain.CatalogPrebindAliasSpec{
					{GameID: "a", ProductID: "sku-2", ConceptID: "100"},
					{GameID: "a", ProductID: "sku-3", ConceptID: "200"},
				},
			},
			wantErrContains: "concept_id",
		},
		{
			name: "более свежий Metacritic без user score при наличии его у старого отклоняется",
			state: domain.RepairInspectState{
				HasIdentity: true,
				Games: map[string]domain.RepairGameRecord{
					"a": {
						ID: "a", ConceptID: "100", Title: "Game",
						Metacritic: domain.MetacriticRecord{
							Score: intPtr(80), UserScore: intPtr(84), UserCount: intPtr(120),
							URL: strPtr("https://www.metacritic.com/game/example/"), CheckedAt: &t1,
						},
					},
					"b": {
						ID: "b", ConceptID: "100", Title: "Game", Active: true,
						Metacritic: domain.MetacriticRecord{
							Score: intPtr(81),
							URL:   strPtr("https://www.metacritic.com/game/example/"), CheckedAt: &t2,
						},
					},
				},
				Aliases: map[string]domain.CatalogAliasBinding{
					"a": {ProductID: "a", GameID: "a"},
					"b": {ProductID: "b", GameID: "b"},
				},
			},
			manifest: domain.CatalogIdentityRepairManifest{
				Version: 1,
				Merges:  []domain.CatalogIdentityMergeSpec{{SurvivorID: "a", AbsorbedID: "b", ConceptID: "100"}},
			},
			wantErrContains: "resolve_providers.metacritic",
		},
		{
			name: "два prebind на одну игру с разными historical_title отклоняются",
			state: domain.RepairInspectState{
				HasIdentity: true,
				Games: map[string]domain.RepairGameRecord{
					"a": {ID: "a", ConceptID: "100", Title: "Game"},
				},
				Aliases: map[string]domain.CatalogAliasBinding{
					"a": {ProductID: "a", GameID: "a"},
				},
			},
			manifest: domain.CatalogIdentityRepairManifest{
				Version: 1,
				PrebindAliases: []domain.CatalogPrebindAliasSpec{
					{GameID: "a", ProductID: "sku-2", ConceptID: "100", HistoricalTitle: "Old Title 1"},
					{GameID: "a", ProductID: "sku-3", ConceptID: "100", HistoricalTitle: "Old Title 2"},
				},
			},
			wantErrContains: "конфликт historical_title",
		},
		{
			name: "повторный no-op merge отклоняет ошибочные earlier_id и чужой later_id",
			state: domain.RepairInspectState{
				HasIdentity: true,
				Games: map[string]domain.RepairGameRecord{
					"a": {
						ID: "a", ConceptID: "100", Title: "Game", Active: true,
						Memberships: []domain.CatalogMembershipRecord{
							{ID: 10, GameID: "a", FirstSeenAt: t1, LastSeenAt: t2},
						},
					},
					"other": {
						ID: "other", ConceptID: "200", Title: "Other", Active: true,
						Memberships: []domain.CatalogMembershipRecord{
							{ID: 99, GameID: "other", FirstSeenAt: t1, LastSeenAt: t2},
						},
					},
				},
				Aliases: map[string]domain.CatalogAliasBinding{
					"a": {ProductID: "a", GameID: "a"},
					"b": {ProductID: "b", GameID: "a"},
				},
			},
			manifest: domain.CatalogIdentityRepairManifest{
				Version: 1,
				Merges: []domain.CatalogIdentityMergeSpec{{
					SurvivorID: "a", AbsorbedID: "b", ConceptID: "100",
					StitchMemberships: []domain.CatalogMembershipStitchSpec{{EarlierID: 777, LaterID: 99}},
				}},
			},
			wantErrContains: "принадлежит другой игре",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := PlanCatalogIdentityRepair(tt.manifest, tt.state)
			require.ErrorContains(t, err, tt.wantErrContains)
		})
	}
}

func TestCatalogIdentityRepair_SQLFailureAfterFirstMergeRollsBackAllTables(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "sql-rollback.db"))
	require.NoError(t, err)
	defer db.Close()
	repo := sqlite.NewRepository(db)

	_, err = db.ExecContext(ctx, `
INSERT INTO games (id, concept_id, title, store_url, active)
VALUES ('g1-a', '101', 'First Game', 'https://store.playstation.com/tr-tr/concept/101', 0),
       ('g1-b', '101', 'First Game', 'https://store.playstation.com/tr-tr/concept/101', 1),
       ('g2-a', '102', 'Second Game', 'https://store.playstation.com/tr-tr/concept/102', 0),
       ('g2-b', '102', 'Second Game', 'https://store.playstation.com/tr-tr/concept/102', 1);
INSERT INTO game_product_aliases (product_id, game_id)
VALUES ('g1-a', 'g1-a'), ('g1-b', 'g1-b'), ('g2-a', 'g2-a'), ('g2-b', 'g2-b');
INSERT INTO catalog_memberships (id, game_id, added_on, removed_on, first_seen_at, last_seen_at, added_on_source)
VALUES (1, 'g1-a', '2025-01-01', '2026-12-19', '2026-07-25T10:00:00Z', '2026-12-18T10:00:00Z', 'announcement'),
       (2, 'g1-b', '2026-12-19', NULL,         '2026-12-19T10:00:00Z', '2026-12-19T10:00:00Z', 'observed'),
       (3, 'g2-a', '2025-02-01', '2026-12-19', '2026-07-25T10:00:00Z', '2026-12-18T10:00:00Z', 'announcement'),
       (4, 'g2-b', '2026-12-19', NULL,         '2026-12-19T10:00:00Z', '2026-12-19T10:00:00Z', 'observed');
INSERT INTO users (id, google_subject, email, display_name) VALUES (1, 'sub-1', 'u@example.com', 'U');
INSERT INTO user_favorites (user_id, game_id) VALUES (1, 'g1-b');
INSERT INTO game_genres (game_id, genre) VALUES ('g1-b', 'ACTION');

-- Имитируем SQL-ошибку на втором merge уже после завершения всех записей первого merge.
CREATE TRIGGER fail_second_delete BEFORE DELETE ON games
WHEN OLD.id = 'g2-b'
BEGIN
  SELECT RAISE(ABORT, 'simulated sql failure');
END;
`)
	require.NoError(t, err)

	manifest, err := ParseCatalogIdentityRepairManifest([]byte(`{
  "version": 1,
  "merges": [
    {"survivor_id": "g1-a", "absorbed_id": "g1-b", "concept_id": "101", "stitch_memberships": [{"earlier_id": 1, "later_id": 2}]},
    {"survivor_id": "g2-a", "absorbed_id": "g2-b", "concept_id": "102", "stitch_memberships": [{"earlier_id": 3, "later_id": 4}]}
  ]
}`))
	require.NoError(t, err)

	_, err = repo.ApplyCatalogIdentityRepair(ctx, func(state domain.RepairInspectState) (domain.RepairExecutionPlan, error) {
		return PlanCatalogIdentityRepair(manifest, state)
	})
	require.ErrorContains(t, err, "simulated sql failure")

	// Проверяем полный откат первого merge во всех затронутых таблицах.
	var gameCount, memCount int
	var aliasGameID, favGameID string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM games`).Scan(&gameCount))
	require.Equal(t, 4, gameCount)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_memberships`).Scan(&memCount))
	require.Equal(t, 4, memCount)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT game_id FROM game_product_aliases WHERE product_id = 'g1-b'`).Scan(&aliasGameID))
	require.Equal(t, "g1-b", aliasGameID)
	require.NoError(t, db.QueryRowContext(ctx, `SELECT game_id FROM user_favorites WHERE user_id = 1`).Scan(&favGameID))
	require.Equal(t, "g1-b", favGameID)
}
