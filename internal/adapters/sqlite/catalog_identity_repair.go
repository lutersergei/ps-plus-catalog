package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/lutersergei/ps-plus-catalog/internal/domain"
)

type queryable interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// InspectCatalogIdentities читает согласованный срез БД в одной read-only
// транзакции. Работает с v2 (до миграции 0003) и v3 схемами.
func (r *Repository) InspectCatalogIdentities(ctx context.Context) (domain.RepairInspectState, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.RepairInspectState{}, fmt.Errorf("begin read-only inspect: %w", err)
	}
	defer tx.Rollback()
	return loadRepairInspectState(ctx, tx)
}

// ApplyCatalogIdentityRepair удерживает блокировку синхронизации, загружает
// состояние в транзакции, вызывает чистый планировщик и атомарно применяет план.
func (r *Repository) ApplyCatalogIdentityRepair(
	ctx context.Context,
	planner func(domain.RepairInspectState) (domain.RepairExecutionPlan, error),
) (domain.RepairApplyResult, error) {
	var result domain.RepairApplyResult
	if planner == nil {
		return result, fmt.Errorf("apply catalog identity repair: nil planner")
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return result, fmt.Errorf("begin catalog identity repair: %w", err)
	}
	defer tx.Rollback()
	if err := acquireCatalogSyncLock(ctx, tx); err != nil {
		return result, err
	}

	state, err := loadRepairInspectState(ctx, tx)
	if err != nil {
		return result, fmt.Errorf("load repair state: %w", err)
	}
	plan, err := planner(state)
	if err != nil {
		return result, err
	}
	result.SkippedMerges = plan.SkippedMerges
	result.SkippedPrebinds = plan.SkippedPrebinds

	for _, action := range plan.Merges {
		movedFavs, err := executeRepairMerge(ctx, tx, action)
		if err != nil {
			return result, fmt.Errorf("merge %s <- %s: %w", action.SurvivorID, action.AbsorbedID, err)
		}
		result.AppliedMerges++
		result.StitchedMemberships += len(action.Stitches)
		result.MovedFavorites += movedFavs
	}

	for _, action := range plan.Prebinds {
		if err := executeRepairPrebind(ctx, tx, action); err != nil {
			return result, fmt.Errorf("prebind %s -> %s: %w", action.Alias.ProductID, action.Alias.GameID, err)
		}
		result.AppliedPrebinds++
	}

	if err := checkForeignKeys(ctx, tx); err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("commit catalog identity repair: %w", err)
	}
	return result, nil
}

func loadRepairInspectState(ctx context.Context, q queryable) (domain.RepairInspectState, error) {
	state := domain.RepairInspectState{
		Games:   make(map[string]domain.RepairGameRecord),
		Aliases: make(map[string]domain.CatalogAliasBinding),
	}

	hasConceptCol, err := hasColumn(ctx, q, "games", "concept_id")
	if err != nil {
		return state, err
	}
	hasAliasTable, err := hasTable(ctx, q, "game_product_aliases")
	if err != nil {
		return state, err
	}
	hasFavTable, err := hasTable(ctx, q, "user_favorites")
	if err != nil {
		return state, err
	}
	state.HasIdentity = hasConceptCol && hasAliasTable

	conceptExpr := "''"
	if hasConceptCol {
		conceptExpr = "COALESCE(concept_id, '')"
	}

	rows, err := q.QueryContext(ctx, `
SELECT id, `+conceptExpr+`, title, COALESCE(title_en, ''), COALESCE(release_year, 0),
       COALESCE(platforms, ''), COALESCE(image_url, ''), COALESCE(store_url, ''), active,
       metacritic_score, metacritic_url, metacritic_user_score, metacritic_user_count, mc_checked_at,
       opencritic_score, opencritic_id, opencritic_url, opencritic_player_score, opencritic_player_count, oc_checked_at,
       hltb_main_extra, hltb_rating, hltb_id, hltb_url, hltb_checked_at,
       spoken_langs, screen_langs, langs_checked_at
FROM games
ORDER BY id`)
	if err != nil {
		return state, fmt.Errorf("query games for repair: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var rec domain.RepairGameRecord
		var platformsRaw string
		var active int
		var mcScore, mcUser, mcUserCount sql.NullInt64
		var mcURL sql.NullString
		var mcChecked sql.NullTime
		var ocScore, ocID, ocPlayer, ocPlayerCount sql.NullInt64
		var ocURL sql.NullString
		var ocChecked sql.NullTime
		var hltbMain, hltbRating, hltbID sql.NullInt64
		var hltbURL sql.NullString
		var hltbChecked sql.NullTime
		var spoken, screen sql.NullString
		var langsChecked sql.NullTime

		if err := rows.Scan(
			&rec.ID, &rec.ConceptID, &rec.Title, &rec.TitleEn, &rec.ReleaseYear,
			&platformsRaw, &rec.ImageURL, &rec.StoreURL, &active,
			&mcScore, &mcURL, &mcUser, &mcUserCount, &mcChecked,
			&ocScore, &ocID, &ocURL, &ocPlayer, &ocPlayerCount, &ocChecked,
			&hltbMain, &hltbRating, &hltbID, &hltbURL, &hltbChecked,
			&spoken, &screen, &langsChecked,
		); err != nil {
			return state, fmt.Errorf("scan game for repair: %w", err)
		}
		rec.Platforms = domain.ParsePlatforms(platformsRaw)
		rec.Active = active != 0
		rec.Metacritic = domain.MetacriticRecord{
			Score:     optionalInt64(mcScore),
			URL:       optionalStringPtr(mcURL),
			UserScore: optionalInt64(mcUser),
			UserCount: optionalInt64(mcUserCount),
			CheckedAt: optionalTimePtr(mcChecked),
		}
		rec.OpenCritic = domain.OpenCriticRecord{
			Score:       optionalInt64(ocScore),
			ID:          optionalInt64(ocID),
			URL:         optionalStringPtr(ocURL),
			PlayerScore: optionalInt64(ocPlayer),
			PlayerCount: optionalInt64(ocPlayerCount),
			CheckedAt:   optionalTimePtr(ocChecked),
		}
		rec.HLTB = domain.HLTBRecord{
			MainExtra: optionalInt64(hltbMain),
			Rating:    optionalInt64(hltbRating),
			ID:        optionalInt64(hltbID),
			URL:       optionalStringPtr(hltbURL),
			CheckedAt: optionalTimePtr(hltbChecked),
		}
		rec.Languages = domain.LanguagesRecord{
			SpokenRaw: optionalStringPtr(spoken),
			ScreenRaw: optionalStringPtr(screen),
			CheckedAt: optionalTimePtr(langsChecked),
		}
		state.Games[rec.ID] = rec
	}
	if err := rows.Err(); err != nil {
		return state, fmt.Errorf("query games for repair: %w", err)
	}

	if err := loadRepairMemberships(ctx, q, state.Games); err != nil {
		return state, err
	}
	if err := loadRepairGenres(ctx, q, state.Games); err != nil {
		return state, err
	}
	if hasFavTable {
		if err := loadRepairFavoriteCounts(ctx, q, state.Games); err != nil {
			return state, err
		}
	}
	if hasAliasTable {
		if err := loadRepairAliases(ctx, q, state.Games, state.Aliases); err != nil {
			return state, err
		}
	}
	return state, nil
}

func loadRepairMemberships(ctx context.Context, q queryable, games map[string]domain.RepairGameRecord) error {
	rows, err := q.QueryContext(ctx, `
SELECT id, game_id, added_on, removed_on, first_seen_at, last_seen_at,
       COALESCE(added_on_source, ''), COALESCE(source_url, '')
FROM catalog_memberships
ORDER BY game_id, first_seen_at, id`)
	if err != nil {
		return fmt.Errorf("query memberships for repair: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var m domain.CatalogMembershipRecord
		var addedOn, removedOn sql.NullTime
		if err := rows.Scan(
			&m.ID, &m.GameID, &addedOn, &removedOn,
			&m.FirstSeenAt, &m.LastSeenAt, &m.AddedOnSource, &m.SourceURL,
		); err != nil {
			return fmt.Errorf("scan membership for repair: %w", err)
		}
		m.AddedOn = optionalTimePtr(addedOn)
		m.RemovedOn = optionalTimePtr(removedOn)
		if rec, ok := games[m.GameID]; ok {
			rec.Memberships = append(rec.Memberships, m)
			games[m.GameID] = rec
		}
	}
	return rows.Err()
}

func loadRepairGenres(ctx context.Context, q queryable, games map[string]domain.RepairGameRecord) error {
	rows, err := q.QueryContext(ctx, `SELECT game_id, genre FROM game_genres ORDER BY game_id, genre`)
	if err != nil {
		return fmt.Errorf("query game_genres for repair: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var gameID, genre string
		if err := rows.Scan(&gameID, &genre); err != nil {
			return fmt.Errorf("scan game_genres for repair: %w", err)
		}
		if rec, ok := games[gameID]; ok {
			rec.Genres = append(rec.Genres, genre)
			games[gameID] = rec
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	srcRows, err := q.QueryContext(ctx, `
SELECT game_id, source, genre, source_genre_id
FROM game_source_genres
ORDER BY game_id, source, genre`)
	if err != nil {
		return fmt.Errorf("query game_source_genres for repair: %w", err)
	}
	defer srcRows.Close()
	for srcRows.Next() {
		var gameID string
		var sg domain.RepairSourceGenre
		var sourceID sql.NullInt64
		if err := srcRows.Scan(&gameID, &sg.Source, &sg.Genre, &sourceID); err != nil {
			return fmt.Errorf("scan game_source_genres for repair: %w", err)
		}
		sg.SourceID = optionalInt64(sourceID)
		if rec, ok := games[gameID]; ok {
			rec.SourceGenres = append(rec.SourceGenres, sg)
			games[gameID] = rec
		}
	}
	return srcRows.Err()
}

func loadRepairFavoriteCounts(ctx context.Context, q queryable, games map[string]domain.RepairGameRecord) error {
	rows, err := q.QueryContext(ctx, `SELECT game_id, COUNT(*) FROM user_favorites GROUP BY game_id`)
	if err != nil {
		return fmt.Errorf("query user_favorites counts for repair: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var gameID string
		var count int
		if err := rows.Scan(&gameID, &count); err != nil {
			return fmt.Errorf("scan user_favorites count: %w", err)
		}
		if rec, ok := games[gameID]; ok {
			rec.FavoriteCount = count
			games[gameID] = rec
		}
	}
	return rows.Err()
}

func loadRepairAliases(
	ctx context.Context,
	q queryable,
	games map[string]domain.RepairGameRecord,
	aliases map[string]domain.CatalogAliasBinding,
) error {
	rows, err := q.QueryContext(ctx, `
SELECT product_id, game_id, COALESCE(historical_title, '')
FROM game_product_aliases
ORDER BY product_id`)
	if err != nil {
		return fmt.Errorf("query game_product_aliases for repair: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var b domain.CatalogAliasBinding
		if err := rows.Scan(&b.ProductID, &b.GameID, &b.HistoricalTitle); err != nil {
			return fmt.Errorf("scan game_product_aliases: %w", err)
		}
		aliases[b.ProductID] = b
		if rec, ok := games[b.GameID]; ok {
			rec.Aliases = append(rec.Aliases, domain.CatalogProductAlias{
				ProductID:       b.ProductID,
				HistoricalTitle: b.HistoricalTitle,
			})
			games[b.GameID] = rec
		}
	}
	return rows.Err()
}

func executeRepairMerge(ctx context.Context, tx *sql.Tx, action domain.RepairMergeAction) (int64, error) {
	activeInt := 0
	if action.Active {
		activeInt = 1
	}
	// Используем UPDATE (никогда INSERT OR REPLACE, чтобы не сработал ON DELETE CASCADE).
	if _, err := tx.ExecContext(ctx, `
UPDATE games
SET concept_id = NULLIF(?, ''),
    title = ?,
    title_en = ?,
    release_year = ?,
    platforms = ?,
    image_url = ?,
    store_url = ?,
    active = ?,
    metacritic_score = ?,
    metacritic_url = ?,
    metacritic_user_score = ?,
    metacritic_user_count = ?,
    mc_checked_at = ?,
    opencritic_score = ?,
    opencritic_id = ?,
    opencritic_url = ?,
    opencritic_player_score = ?,
    opencritic_player_count = ?,
    oc_checked_at = ?,
    hltb_main_extra = ?,
    hltb_rating = ?,
    hltb_id = ?,
    hltb_url = ?,
    hltb_checked_at = ?,
    spoken_langs = ?,
    screen_langs = ?,
    langs_checked_at = ?
WHERE id = ?`,
		action.ConceptID,
		action.Title,
		action.TitleEn,
		action.ReleaseYear,
		strings.Join(action.Platforms, ", "),
		action.ImageURL,
		action.StoreURL,
		activeInt,
		pointerValue(action.Metacritic.Score),
		pointerValue(action.Metacritic.URL),
		pointerValue(action.Metacritic.UserScore),
		pointerValue(action.Metacritic.UserCount),
		timePtrValue(action.Metacritic.CheckedAt),
		pointerValue(action.OpenCritic.Score),
		pointerValue(action.OpenCritic.ID),
		pointerValue(action.OpenCritic.URL),
		pointerValue(action.OpenCritic.PlayerScore),
		pointerValue(action.OpenCritic.PlayerCount),
		timePtrValue(action.OpenCritic.CheckedAt),
		pointerValue(action.HLTB.MainExtra),
		pointerValue(action.HLTB.Rating),
		pointerValue(action.HLTB.ID),
		pointerValue(action.HLTB.URL),
		timePtrValue(action.HLTB.CheckedAt),
		pointerValue(action.Languages.SpokenRaw),
		pointerValue(action.Languages.ScreenRaw),
		timePtrValue(action.Languages.CheckedAt),
		action.SurvivorID,
	); err != nil {
		return 0, fmt.Errorf("update survivor game: %w", err)
	}

	// Переносим избранное с сохранением более раннего created_at при коллизии.
	favRes, err := tx.ExecContext(ctx, `
INSERT INTO user_favorites (user_id, game_id, created_at)
SELECT user_id, ?, created_at
FROM user_favorites
WHERE game_id = ?
ON CONFLICT(user_id, game_id) DO UPDATE SET
  created_at = CASE
    WHEN excluded.created_at < user_favorites.created_at THEN excluded.created_at
    ELSE user_favorites.created_at
  END`, action.SurvivorID, action.AbsorbedID)
	if err != nil {
		return 0, fmt.Errorf("merge user_favorites: %w", err)
	}
	movedFavs, _ := favRes.RowsAffected()
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_favorites WHERE game_id = ?`, action.AbsorbedID); err != nil {
		return 0, fmt.Errorf("delete absorbed user_favorites: %w", err)
	}

	// Явно сливаем жанры (у этих таблиц нет FK на games).
	if err := setGenres(ctx, tx, action.SurvivorID, action.Genres); err != nil {
		return 0, fmt.Errorf("merge game_genres: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM game_genres WHERE game_id = ?`, action.AbsorbedID); err != nil {
		return 0, fmt.Errorf("delete absorbed game_genres: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM game_source_genres WHERE game_id IN (?, ?)`, action.SurvivorID, action.AbsorbedID); err != nil {
		return 0, fmt.Errorf("clear game_source_genres: %w", err)
	}
	if len(action.SourceGenres) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
INSERT INTO game_source_genres (game_id, source, genre, source_genre_id)
VALUES (?, ?, ?, ?)`)
		if err != nil {
			return 0, fmt.Errorf("prepare game_source_genres: %w", err)
		}
		defer stmt.Close()
		for _, sg := range action.SourceGenres {
			if _, err := stmt.ExecContext(ctx, action.SurvivorID, sg.Source, sg.Genre, pointerValue(sg.SourceID)); err != nil {
				return 0, fmt.Errorf("insert merged source genre: %w", err)
			}
		}
	}

	// Склеиваем периоды строго в порядке: удалить поздний -> обновить ранний ->
	// перепривязать все оставшиеся периоды поглощаемой строки к survivor.
	// Такой порядок гарантирует отсутствие конфликта с idx_catalog_memberships_open.
	for _, stitch := range action.Stitches {
		if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_memberships WHERE id = ?`, stitch.DeleteID); err != nil {
			return 0, fmt.Errorf("delete stitched membership %d: %w", stitch.DeleteID, err)
		}
		var removedVal any
		if stitch.NewRemovedOn != nil {
			removedVal = stitch.NewRemovedOn.UTC().Format("2006-01-02")
		}
		var addedVal any
		if stitch.NewAddedOn != nil {
			addedVal = stitch.NewAddedOn.UTC().Format("2006-01-02")
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE catalog_memberships
SET last_seen_at = ?,
    removed_on = ?,
    added_on = ?,
    added_on_source = NULLIF(?, ''),
    source_url = NULLIF(?, '')
WHERE id = ?`,
			stitch.NewLastSeenAt.UTC().Format(time.RFC3339Nano),
			removedVal,
			addedVal,
			stitch.NewAddedSource,
			stitch.NewSourceURL,
			stitch.KeepID,
		); err != nil {
			return 0, fmt.Errorf("update stitched membership %d: %w", stitch.KeepID, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE catalog_memberships SET game_id = ? WHERE game_id = ?`,
		action.SurvivorID, action.AbsorbedID,
	); err != nil {
		return 0, fmt.Errorf("reparent catalog_memberships: %w", err)
	}

	// Перенаправляем все алиасы до удаления поглощаемой строки (иначе ON DELETE CASCADE удалит их).
	if _, err := tx.ExecContext(ctx, `
UPDATE game_product_aliases SET game_id = ? WHERE game_id = ?`,
		action.SurvivorID, action.AbsorbedID,
	); err != nil {
		return 0, fmt.Errorf("repoint game_product_aliases: %w", err)
	}
	if err := upsertRepairAlias(ctx, tx, action.AbsorbedAlias); err != nil {
		return 0, fmt.Errorf("upsert absorbed alias: %w", err)
	}
	if err := upsertRepairAlias(ctx, tx, action.SurvivorAlias); err != nil {
		return 0, fmt.Errorf("upsert survivor alias: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM games WHERE id = ?`, action.AbsorbedID); err != nil {
		return 0, fmt.Errorf("delete absorbed game: %w", err)
	}
	if err := recomputeAverages(ctx, tx, action.SurvivorID); err != nil {
		return 0, fmt.Errorf("recompute averages: %w", err)
	}

	var dangling int
	if err := tx.QueryRowContext(ctx, `
SELECT (SELECT COUNT(*) FROM game_genres WHERE game_id = ?)
     + (SELECT COUNT(*) FROM game_source_genres WHERE game_id = ?)`,
		action.AbsorbedID, action.AbsorbedID,
	).Scan(&dangling); err != nil {
		return 0, fmt.Errorf("verify no dangling genres: %w", err)
	}
	if dangling > 0 {
		return 0, fmt.Errorf("остались висячие строки жанров (%d) для %s", dangling, action.AbsorbedID)
	}
	return movedFavs, nil
}

func executeRepairPrebind(ctx context.Context, tx *sql.Tx, action domain.RepairPrebindAction) error {
	if action.ConceptID != "" {
		if _, err := tx.ExecContext(ctx, `
UPDATE games
SET concept_id = COALESCE(NULLIF(concept_id, ''), ?)
WHERE id = ?`, action.ConceptID, action.Alias.GameID); err != nil {
			return fmt.Errorf("backfill concept_id on prebind: %w", err)
		}
	}
	if action.GameSelfAlias != nil {
		if err := upsertRepairAlias(ctx, tx, *action.GameSelfAlias); err != nil {
			return fmt.Errorf("upsert game self alias on prebind: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO game_product_aliases (product_id, game_id, historical_title)
VALUES (?, ?, NULLIF(?, ''))`,
		action.Alias.ProductID,
		action.Alias.GameID,
		action.Alias.HistoricalTitle,
	); err != nil {
		return fmt.Errorf("insert prebind alias: %w", err)
	}
	return nil
}

func upsertRepairAlias(ctx context.Context, tx *sql.Tx, alias domain.CatalogAliasBinding) error {
	_, err := tx.ExecContext(ctx, `
INSERT INTO game_product_aliases (product_id, game_id, historical_title)
VALUES (?, ?, NULLIF(?, ''))
ON CONFLICT(product_id) DO UPDATE SET
  game_id = excluded.game_id,
  historical_title = COALESCE(NULLIF(excluded.historical_title, ''), game_product_aliases.historical_title)`,
		alias.ProductID,
		alias.GameID,
		alias.HistoricalTitle,
	)
	return err
}

func checkForeignKeys(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("foreign_key_check: %w", err)
	}
	defer rows.Close()
	if rows.Next() {
		var table, parent string
		var rowID sql.NullInt64
		var fkID int
		if err := rows.Scan(&table, &rowID, &parent, &fkID); err != nil {
			return fmt.Errorf("foreign_key_check violation (scan failed: %w)", err)
		}
		return fmt.Errorf("нарушение внешнего ключа: table=%s rowid=%v parent=%s fk=%d", table, rowID, parent, fkID)
	}
	return rows.Err()
}

func hasTable(ctx context.Context, q queryable, table string) (bool, error) {
	var exists bool
	if err := q.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)`,
		table,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("check table %s: %w", table, err)
	}
	return exists, nil
}

func hasColumn(ctx context.Context, q queryable, table, column string) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, fmt.Errorf("check column %s.%s: %w", table, column, err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func optionalStringPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func optionalTimePtr(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	t := v.Time
	return &t
}

func timePtrValue(v *time.Time) any {
	if v == nil {
		return nil
	}
	return v.UTC()
}
