-- Стабильная идентичность карточек каталога при смене SKU (CUSA <-> PPSA).
-- games.id остаётся постоянным ключом карточки; game_product_aliases связывает
-- все наблюдавшиеся product_id с каноническим games.id.

ALTER TABLE games ADD COLUMN concept_id TEXT;

CREATE TABLE IF NOT EXISTS game_product_aliases (
	product_id       TEXT PRIMARY KEY NOT NULL,
	game_id          TEXT NOT NULL,
	historical_title TEXT,
	FOREIGN KEY (game_id) REFERENCES games(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_game_product_aliases_game
	ON game_product_aliases(game_id);

CREATE INDEX IF NOT EXISTS idx_games_concept_id
	ON games(concept_id) WHERE concept_id IS NOT NULL;

INSERT OR IGNORE INTO game_product_aliases (product_id, game_id)
SELECT id, id FROM games;
