package app

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/lutersergei/ps-plus-catalog/internal/adapters/sqlite"
	"github.com/stretchr/testify/require"
)

func TestRunRepairCatalogIdentities_ReportAndApply(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "catalog.db")

	db, err := sqlite.Open(ctx, dbPath)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
INSERT INTO games (id, concept_id, title, store_url, active, platforms)
VALUES ('sku-ps5', '10001404', 'Syberia - The World Before', 'https://store.playstation.com/tr-tr/concept/10001404', 0, 'PS5'),
       ('sku-ps4', '10001404', 'Syberia - The World Before', 'https://store.playstation.com/tr-tr/concept/10001404', 1, 'PS4');
INSERT INTO game_product_aliases (product_id, game_id) VALUES ('sku-ps5', 'sku-ps5'), ('sku-ps4', 'sku-ps4');
INSERT INTO catalog_memberships (id, game_id, added_on, removed_on, first_seen_at, last_seen_at, added_on_source)
VALUES (1, 'sku-ps5', '2025-03-18', '2026-12-19', '2026-07-25T10:00:00Z', '2026-12-18T10:00:00Z', 'announcement'),
       (2, 'sku-ps4', '2026-12-19', NULL,         '2026-12-19T10:00:00Z', '2026-12-19T10:00:00Z', 'observed');
`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	// 1. Read-only отчёт.
	var reportOut, reportErr bytes.Buffer
	code := Run([]string{"repair-catalog-identities", "-db", dbPath}, Assets{}, &reportOut, &reportErr)
	require.Equal(t, 0, code, reportErr.String())
	require.Contains(t, reportOut.String(), "concept_id=10001404 (2 записей)")

	// 2. Применение манифеста.
	manifestPath := filepath.Join(tmpDir, "manifest.json")
	require.NoError(t, os.WriteFile(manifestPath, []byte(`{
  "version": 1,
  "merges": [{
    "survivor_id": "sku-ps5",
    "absorbed_id": "sku-ps4",
    "concept_id": "10001404",
    "stitch_memberships": [{"earlier_id": 1, "later_id": 2}]
  }]
}`), 0o600))

	var applyOut, applyErr bytes.Buffer
	code = Run([]string{"repair-catalog-identities", "-db", dbPath, "-apply", manifestPath}, Assets{}, &applyOut, &applyErr)
	require.Equal(t, 0, code, applyErr.String())
	require.Contains(t, applyOut.String(), "применено слияний: 1")
	require.Contains(t, applyOut.String(), "склеено периодов присутствия: 1")

	// 3. Повторный отчёт больше не показывает дублей.
	var afterOut, afterErr bytes.Buffer
	code = Run([]string{"repair-catalog-identities", "-db", dbPath}, Assets{}, &afterOut, &afterErr)
	require.Equal(t, 0, code, afterErr.String())
	require.Contains(t, afterOut.String(), "Групп с общим concept_id (>= 2 записей): 0")
}
