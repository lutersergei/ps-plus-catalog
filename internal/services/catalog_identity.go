package services

import (
	"fmt"
	"sort"
	"strings"

	"github.com/lutersergei/ps-plus-catalog/internal/domain"
)

type listingIdentityKey struct {
	conceptID   string
	strictTitle string
}

// planCatalogSnapshot рассчитывает атомарный план применения снимка каталога
// без I/O. Известные product_id всегда резервируются первыми; новый алиас
// выводится только для ранее неизвестного product_id, 1-к-1 заменяющего
// пропадающую активную карточку с тем же concept_id и точным полным названием.
func planCatalogSnapshot(
	incoming []domain.CatalogGame,
	state domain.CatalogSnapshotState,
	allowShrink bool,
) (domain.CatalogSnapshotPlan, error) {
	if len(incoming) == 0 {
		return domain.CatalogSnapshotPlan{}, fmt.Errorf("apply catalog snapshot: empty catalog")
	}

	normalized, err := normalizeIncomingCatalogGames(incoming)
	if err != nil {
		return domain.CatalogSnapshotPlan{}, err
	}

	aliasToGame := make(map[string]string, len(state.Aliases)+len(state.Games))
	for productID, gameID := range state.Aliases {
		aliasToGame[productID] = gameID
	}
	for gameID := range state.Games {
		if _, exists := aliasToGame[gameID]; !exists {
			aliasToGame[gameID] = gameID
		}
	}

	existingSKUCount := make(map[string]int, len(state.Games))
	for _, gameID := range aliasToGame {
		existingSKUCount[gameID]++
	}

	mappedByCanonical := make(map[string][]domain.CatalogGame, len(normalized))
	unknownIncoming := make([]domain.CatalogGame, 0)
	for _, game := range normalized {
		if canonicalID, known := aliasToGame[game.ID]; known {
			if _, exists := state.Games[canonicalID]; !exists {
				return domain.CatalogSnapshotPlan{}, fmt.Errorf(
					"алиас %q ссылается на отсутствующую игру %q",
					game.ID,
					canonicalID,
				)
			}
			mappedByCanonical[canonicalID] = append(mappedByCanonical[canonicalID], game)
			continue
		}
		unknownIncoming = append(unknownIncoming, game)
	}

	disappearing := make(map[string]domain.CatalogExistingGame)
	for gameID, existing := range state.Games {
		if existing.Active && len(mappedByCanonical[gameID]) == 0 {
			disappearing[gameID] = existing
		}
	}

	// Индексируем строгие ключи по всему снимку и всем ранее активным играм,
	// а не только по несопоставленному остатку, чтобы не склеивать пары при
	// неоднозначности в пределах одного concept_id.
	priorActiveByKey := make(map[listingIdentityKey][]domain.CatalogExistingGame)
	for _, existing := range state.Games {
		if !existing.Active {
			continue
		}
		key, ok := existingListingKey(existing)
		if !ok {
			continue
		}
		priorActiveByKey[key] = append(priorActiveByKey[key], existing)
	}
	incomingByKey := make(map[listingIdentityKey][]domain.CatalogGame)
	for _, game := range normalized {
		key, ok := incomingListingKey(game)
		if !ok {
			continue
		}
		incomingByKey[key] = append(incomingByKey[key], game)
	}

	var plan domain.CatalogSnapshotPlan
	inferredCount := make(map[string]int)
	reviewSeen := make(map[listingIdentityKey]bool)
	newGames := make([]domain.CatalogGame, 0, len(unknownIncoming))

	for _, game := range unknownIncoming {
		key, ok := incomingListingKey(game)
		if !ok {
			newGames = append(newGames, game)
			continue
		}
		priorList := priorActiveByKey[key]
		inList := incomingByKey[key]
		if len(priorList) == 1 && len(inList) == 1 {
			candidate := priorList[0]
			if _, isDisappearing := disappearing[candidate.ID]; isDisappearing {
				candEn := domain.StrictListingTitle(candidate.TitleEn)
				inEn := domain.StrictListingTitle(game.TitleEn)
				if candEn != "" && inEn != "" && candEn != inEn {
					plan.ReviewCandidates = append(plan.ReviewCandidates, domain.CatalogSnapshotReview{
						Reason:          "различается английское название при совпадении concept_id и локального названия",
						ConceptID:       key.conceptID,
						Title:           game.Title,
						IncomingIDs:     []string{game.ID},
						DisappearingIDs: []string{candidate.ID},
					})
					newGames = append(newGames, game)
					continue
				}
				plan.NewAliases = append(plan.NewAliases, domain.CatalogAliasBinding{
					ProductID: game.ID,
					GameID:    candidate.ID,
				})
				mappedByCanonical[candidate.ID] = append(mappedByCanonical[candidate.ID], game)
				delete(disappearing, candidate.ID)
				inferredCount[candidate.ID]++
				continue
			}
		} else if !reviewSeen[key] {
			disappearingIDs := disappearingIDsFor(priorList, disappearing)
			if len(disappearingIDs) > 0 {
				reviewSeen[key] = true
				inIDs := make([]string, 0, len(inList))
				for _, item := range inList {
					inIDs = append(inIDs, item.ID)
				}
				sort.Strings(inIDs)
				sort.Strings(disappearingIDs)
				plan.ReviewCandidates = append(plan.ReviewCandidates, domain.CatalogSnapshotReview{
					Reason:          "неоднозначное совпадение (не 1-к-1) по concept_id и названию",
					ConceptID:       key.conceptID,
					Title:           game.Title,
					IncomingIDs:     inIDs,
					DisappearingIDs: disappearingIDs,
				})
			}
		}
		newGames = append(newGames, game)
	}

	canonicalIDs := make([]string, 0, len(mappedByCanonical))
	for canonicalID := range mappedByCanonical {
		canonicalIDs = append(canonicalIDs, canonicalID)
	}
	sort.Strings(canonicalIDs)

	plan.Upserts = make([]domain.CatalogGame, 0, len(canonicalIDs)+len(newGames))
	plan.PresentIDs = make([]string, 0, len(canonicalIDs)+len(newGames))

	for _, canonicalID := range canonicalIDs {
		obs := mappedByCanonical[canonicalID]
		existing := state.Games[canonicalID]
		multiSKU := existingSKUCount[canonicalID]+inferredCount[canonicalID] > 1
		resolved, err := resolveCanonicalObservation(canonicalID, existing, obs, multiSKU)
		if err != nil {
			return domain.CatalogSnapshotPlan{}, err
		}
		plan.Upserts = append(plan.Upserts, resolved)
		plan.PresentIDs = append(plan.PresentIDs, canonicalID)
	}

	sort.Slice(newGames, func(i, j int) bool { return newGames[i].ID < newGames[j].ID })
	for _, game := range newGames {
		game.Genres = dedupePreserveOrder(game.Genres)
		plan.Upserts = append(plan.Upserts, game)
		plan.PresentIDs = append(plan.PresentIDs, game.ID)
		plan.NewAliases = append(plan.NewAliases, domain.CatalogAliasBinding{
			ProductID: game.ID,
			GameID:    game.ID,
		})
	}

	sort.Slice(plan.NewAliases, func(i, j int) bool {
		return plan.NewAliases[i].ProductID < plan.NewAliases[j].ProductID
	})

	if !allowShrink && state.ActiveCount > 0 && len(plan.PresentIDs) < int(float64(state.ActiveCount)*(1-catalogShrinkLimit)) {
		return domain.CatalogSnapshotPlan{}, fmt.Errorf(
			"снимок каталога подозрительно мал: было активных %d, в ответе %d (падение > %.0f%%); если это ожидаемо - повторите с -allow-shrink",
			state.ActiveCount,
			len(plan.PresentIDs),
			catalogShrinkLimit*100,
		)
	}

	return plan, nil
}

func normalizeIncomingCatalogGames(incoming []domain.CatalogGame) ([]domain.CatalogGame, error) {
	seen := make(map[string]struct{}, len(incoming))
	out := make([]domain.CatalogGame, 0, len(incoming))
	for _, game := range incoming {
		if strings.TrimSpace(game.ID) == "" {
			return nil, fmt.Errorf("снимок каталога содержит игру с пустым productId (%q)", game.Title)
		}
		if _, dup := seen[game.ID]; dup {
			return nil, fmt.Errorf("снимок каталога содержит дублирующийся productId %q", game.ID)
		}
		seen[game.ID] = struct{}{}
		copyGame := game
		if copyGame.ConceptIDConflict {
			copyGame.ConceptID = ""
		} else {
			copyGame.ConceptID = resolveGameConceptID(game.ConceptID, game.StoreURL)
		}
		copyGame.Genres = append([]string(nil), game.Genres...)
		copyGame.Platforms = append([]string(nil), game.Platforms...)
		out = append(out, copyGame)
	}
	return out, nil
}

func resolveGameConceptID(rawConceptID, rawStoreURL string) string {
	urlConcept := domain.ExtractConceptID(rawStoreURL)
	if strings.TrimSpace(rawConceptID) == "" {
		return urlConcept
	}
	norm := domain.NormalizeConceptID(rawConceptID)
	if norm == "" {
		return ""
	}
	if urlConcept != "" && urlConcept != norm {
		return ""
	}
	return norm
}

func existingEffectiveConcept(existing domain.CatalogExistingGame) string {
	if norm := domain.NormalizeConceptID(existing.ConceptID); norm != "" {
		return norm
	}
	return domain.ExtractConceptID(existing.StoreURL)
}

func existingListingKey(existing domain.CatalogExistingGame) (listingIdentityKey, bool) {
	conceptID := existingEffectiveConcept(existing)
	strictTitle := domain.StrictListingTitle(existing.Title)
	if conceptID == "" || strictTitle == "" {
		return listingIdentityKey{}, false
	}
	return listingIdentityKey{conceptID: conceptID, strictTitle: strictTitle}, true
}

func incomingListingKey(game domain.CatalogGame) (listingIdentityKey, bool) {
	strictTitle := domain.StrictListingTitle(game.Title)
	if game.ConceptID == "" || strictTitle == "" {
		return listingIdentityKey{}, false
	}
	return listingIdentityKey{conceptID: game.ConceptID, strictTitle: strictTitle}, true
}

func disappearingIDsFor(
	candidates []domain.CatalogExistingGame,
	disappearing map[string]domain.CatalogExistingGame,
) []string {
	var ids []string
	for _, candidate := range candidates {
		if _, ok := disappearing[candidate.ID]; ok {
			ids = append(ids, candidate.ID)
		}
	}
	return ids
}

func resolveCanonicalObservation(
	canonicalID string,
	existing domain.CatalogExistingGame,
	observations []domain.CatalogGame,
	multiSKU bool,
) (domain.CatalogGame, error) {
	sorted := append([]domain.CatalogGame(nil), observations...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].ID == canonicalID && sorted[j].ID != canonicalID {
			return true
		}
		if sorted[j].ID == canonicalID && sorted[i].ID != canonicalID {
			return false
		}
		return sorted[i].ID < sorted[j].ID
	})

	if len(sorted) > 1 {
		if err := validateSimultaneousAliasObservations(canonicalID, sorted); err != nil {
			return domain.CatalogGame{}, err
		}
	}

	existingConcept := existingEffectiveConcept(existing)
	for _, obs := range sorted {
		if multiSKU || obs.ID != canonicalID {
			if obs.ConceptIDConflict {
				return domain.CatalogGame{}, fmt.Errorf(
					"противоречивый concept_id для замапленного SKU %q игры %q",
					obs.ID,
					canonicalID,
				)
			}
			if existingConcept != "" && obs.ConceptID != "" && obs.ConceptID != existingConcept {
				return domain.CatalogGame{}, fmt.Errorf(
					"конфликт concept_id для игры %q (SKU %q): сохранён %q, получен %q",
					canonicalID,
					obs.ID,
					existingConcept,
					obs.ConceptID,
				)
			}
		}
	}

	chosen := sorted[0]
	conceptID := ""
	for _, obs := range sorted {
		if obs.ConceptID != "" {
			conceptID = obs.ConceptID
			break
		}
	}
	if conceptID == "" {
		conceptID = existingConcept
	}

	var genres []string
	for _, obs := range sorted {
		genres = append(genres, obs.Genres...)
	}
	genres = dedupePreserveOrder(genres)

	var platforms []string
	if multiSKU {
		platformLists := make([][]string, 0, len(sorted)+1)
		platformLists = append(platformLists, existing.Platforms)
		for _, obs := range sorted {
			platformLists = append(platformLists, obs.Platforms)
		}
		platforms = domain.MergePlatforms(platformLists...)
	} else {
		platforms = append([]string(nil), chosen.Platforms...)
	}

	return domain.CatalogGame{
		ID:          canonicalID,
		ConceptID:   conceptID,
		Title:       chosen.Title,
		TitleEn:     chosen.TitleEn,
		ReleaseYear: chosen.ReleaseYear,
		Genres:      genres,
		Platforms:   platforms,
		ImageURL:    chosen.ImageURL,
		StoreURL:    chosen.StoreURL,
	}, nil
}

func validateSimultaneousAliasObservations(canonicalID string, observations []domain.CatalogGame) error {
	rawIDs := make([]string, 0, len(observations))
	for _, obs := range observations {
		rawIDs = append(rawIDs, obs.ID)
	}

	var seenConcept, seenTitle, seenTitleEn string
	for _, obs := range observations {
		if obs.ConceptID != "" {
			if seenConcept != "" && seenConcept != obs.ConceptID {
				return fmt.Errorf(
					"конфликт одновременных алиасов игры %q (%s): разные concept_id %q и %q",
					canonicalID,
					strings.Join(rawIDs, ", "),
					seenConcept,
					obs.ConceptID,
				)
			}
			seenConcept = obs.ConceptID
		}
		strictTitle := domain.StrictListingTitle(obs.Title)
		if seenTitle != "" && seenTitle != strictTitle {
			return fmt.Errorf(
				"конфликт одновременных алиасов игры %q (%s): разные названия %q и %q",
				canonicalID,
				strings.Join(rawIDs, ", "),
				observations[0].Title,
				obs.Title,
			)
		}
		seenTitle = strictTitle

		strictEn := domain.StrictListingTitle(obs.TitleEn)
		if strictEn != "" {
			if seenTitleEn != "" && seenTitleEn != strictEn {
				return fmt.Errorf(
					"конфликт одновременных алиасов игры %q (%s): разные английские названия",
					canonicalID,
					strings.Join(rawIDs, ", "),
				)
			}
			seenTitleEn = strictEn
		}
	}
	return nil
}

func dedupePreserveOrder(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item == "" {
			continue
		}
		if _, exists := seen[item]; exists {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}
