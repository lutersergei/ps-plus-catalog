package services

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lutersergei/ps-plus-catalog/internal/domain"
)

const catalogIdentityRepairManifestVersion = 1

// ParseCatalogIdentityRepairManifest строго разбирает JSON-манифест ремонта.
func ParseCatalogIdentityRepairManifest(raw []byte) (domain.CatalogIdentityRepairManifest, error) {
	var manifest domain.CatalogIdentityRepairManifest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return domain.CatalogIdentityRepairManifest{}, fmt.Errorf("parse repair manifest: %w", err)
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return domain.CatalogIdentityRepairManifest{}, fmt.Errorf("parse repair manifest: %w", err)
	}
	if manifest.Version != catalogIdentityRepairManifestVersion {
		return domain.CatalogIdentityRepairManifest{}, fmt.Errorf(
			"repair manifest version %d, want %d",
			manifest.Version,
			catalogIdentityRepairManifestVersion,
		)
	}
	return manifest, nil
}

// BuildCatalogIdentityRepairReport строит read-only отчёт по всем concept_id с
// несколькими записями и по играм с несколькими периодами присутствия.
func BuildCatalogIdentityRepairReport(state domain.RepairInspectState) domain.RepairReport {
	byConcept := make(map[string][]domain.RepairGameRecord)
	var multiInterval []domain.RepairGameRecord

	for _, game := range state.Games {
		conceptID := repairEffectiveConcept(game)
		if conceptID != "" {
			byConcept[conceptID] = append(byConcept[conceptID], game)
		}
		if len(game.Memberships) > 1 {
			multiInterval = append(multiInterval, game)
		}
	}

	conceptIDs := make([]string, 0, len(byConcept))
	for conceptID, games := range byConcept {
		if len(games) > 1 {
			conceptIDs = append(conceptIDs, conceptID)
		}
	}
	sort.Strings(conceptIDs)

	groups := make([]domain.RepairConceptGroup, 0, len(conceptIDs))
	for _, conceptID := range conceptIDs {
		games := byConcept[conceptID]
		sort.Slice(games, func(i, j int) bool { return games[i].ID < games[j].ID })
		groups = append(groups, domain.RepairConceptGroup{
			ConceptID:         conceptID,
			Games:             games,
			ProviderConflicts: detectGroupProviderConflicts(games),
		})
	}

	sort.Slice(multiInterval, func(i, j int) bool { return multiInterval[i].ID < multiInterval[j].ID })
	return domain.RepairReport{
		Groups:             groups,
		MultiIntervalGames: multiInterval,
	}
}

// PlanCatalogIdentityRepair проверяет все предусловия манифеста и строит
// атомарный план слияния без выполнения I/O.
func PlanCatalogIdentityRepair(
	manifest domain.CatalogIdentityRepairManifest,
	state domain.RepairInspectState,
) (domain.RepairExecutionPlan, error) {
	if !state.HasIdentity {
		return domain.RepairExecutionPlan{}, fmt.Errorf("схема БД не содержит game_product_aliases и concept_id; сначала примените миграции")
	}

	var plan domain.RepairExecutionPlan
	touchedGames := make(map[string]bool)
	absorbedGames := make(map[string]bool)
	plannedAliases := make(map[string]string, len(state.Aliases))
	for prodID, binding := range state.Aliases {
		plannedAliases[prodID] = binding.GameID
	}
	plannedConcepts := make(map[string]string, len(state.Games))
	plannedHistorical := make(map[string]string, len(state.Games))
	for gameID, game := range state.Games {
		if c := repairEffectiveConcept(game); c != "" {
			plannedConcepts[gameID] = c
		}
		if self, ok := state.Aliases[gameID]; ok && self.HistoricalTitle != "" {
			plannedHistorical[gameID] = self.HistoricalTitle
		}
	}

	for i, spec := range manifest.Merges {
		action, skipped, err := planSingleMerge(spec, state, plannedAliases, plannedConcepts, plannedHistorical, touchedGames)
		if err != nil {
			return domain.RepairExecutionPlan{}, fmt.Errorf("merge[%d] (%s <- %s): %w", i, spec.SurvivorID, spec.AbsorbedID, err)
		}
		if skipped {
			plan.SkippedMerges++
			continue
		}
		touchedGames[action.SurvivorID] = true
		touchedGames[action.AbsorbedID] = true
		absorbedGames[action.AbsorbedID] = true
		plannedConcepts[action.SurvivorID] = action.ConceptID
		if action.SurvivorAlias.HistoricalTitle != "" {
			plannedHistorical[action.SurvivorID] = action.SurvivorAlias.HistoricalTitle
		}
		plannedAliases[action.AbsorbedID] = action.SurvivorID
		for prodID, gameID := range plannedAliases {
			if gameID == action.AbsorbedID {
				plannedAliases[prodID] = action.SurvivorID
			}
		}
		plan.Merges = append(plan.Merges, action)
	}

	for i, spec := range manifest.PrebindAliases {
		action, skipped, err := planSinglePrebind(spec, state, plannedAliases, plannedConcepts, plannedHistorical, absorbedGames)
		if err != nil {
			return domain.RepairExecutionPlan{}, fmt.Errorf("prebind[%d] (%s -> %s): %w", i, spec.ProductID, spec.GameID, err)
		}
		if skipped {
			plan.SkippedPrebinds++
			continue
		}
		plannedAliases[action.Alias.ProductID] = action.Alias.GameID
		plannedConcepts[action.Alias.GameID] = action.ConceptID
		if action.GameSelfAlias != nil && action.GameSelfAlias.HistoricalTitle != "" {
			plannedHistorical[action.Alias.GameID] = action.GameSelfAlias.HistoricalTitle
		}
		plan.Prebinds = append(plan.Prebinds, action)
	}

	return plan, nil
}

func planSingleMerge(
	spec domain.CatalogIdentityMergeSpec,
	state domain.RepairInspectState,
	plannedAliases map[string]string,
	plannedConcepts map[string]string,
	plannedHistorical map[string]string,
	touchedGames map[string]bool,
) (domain.RepairMergeAction, bool, error) {
	survivorID := strings.TrimSpace(spec.SurvivorID)
	absorbedID := strings.TrimSpace(spec.AbsorbedID)
	conceptID := domain.NormalizeConceptID(spec.ConceptID)
	if survivorID == "" || absorbedID == "" || survivorID == absorbedID {
		return domain.RepairMergeAction{}, false, fmt.Errorf("требуются различные непустые survivor_id и absorbed_id")
	}
	if conceptID == "" {
		return domain.RepairMergeAction{}, false, fmt.Errorf("требуется положительный десятичный concept_id")
	}
	if touchedGames[survivorID] || touchedGames[absorbedID] {
		return domain.RepairMergeAction{}, false, fmt.Errorf("одна из записей уже участвует в другом merge этого манифеста")
	}

	survivor, hasSurvivor := state.Games[survivorID]
	if !hasSurvivor {
		return domain.RepairMergeAction{}, false, fmt.Errorf("выжившая игра %q не найдена", survivorID)
	}
	if got := plannedConcepts[survivorID]; got != "" && got != conceptID {
		return domain.RepairMergeAction{}, false, fmt.Errorf("у survivor %q concept_id=%q, ожидали %q", survivorID, got, conceptID)
	}

	absorbed, hasAbsorbed := state.Games[absorbedID]
	if !hasAbsorbed {
		// Идемпотентный no-op: поглощаемая строка уже удалена, алиас указывает на
		// survivor, итоговые периоды склейки принадлежат survivor, а удалённых нет нигде.
		existingAlias, ok := state.Aliases[absorbedID]
		if ok && existingAlias.GameID == survivorID {
			if err := verifyAlreadyStitched(survivor, state, spec.StitchMemberships); err != nil {
				return domain.RepairMergeAction{}, false, err
			}
			return domain.RepairMergeAction{}, true, nil
		}
		return domain.RepairMergeAction{}, false, fmt.Errorf("поглощаемая игра %q не найдена и не привязана к %q", absorbedID, survivorID)
	}

	if got := plannedConcepts[absorbedID]; got != "" && got != conceptID {
		return domain.RepairMergeAction{}, false, fmt.Errorf("у absorbed %q concept_id=%q, ожидали %q", absorbedID, got, conceptID)
	}
	if mapped, ok := plannedAliases[absorbedID]; ok && mapped != absorbedID && mapped != survivorID {
		return domain.RepairMergeAction{}, false, fmt.Errorf("алиас %q уже указывает на %q", absorbedID, mapped)
	}
	if mapped, ok := plannedAliases[survivorID]; ok && mapped != survivorID {
		return domain.RepairMergeAction{}, false, fmt.Errorf("survivor %q уже является алиасом для %q", survivorID, mapped)
	}

	if err := checkNoOverlappingMemberships(survivor.Memberships, absorbed.Memberships); err != nil {
		return domain.RepairMergeAction{}, false, err
	}

	stitches, err := planMembershipStitches(survivor, absorbed, spec.StitchMemberships)
	if err != nil {
		return domain.RepairMergeAction{}, false, err
	}

	mc, err := mergeMetacritic(survivor.Metacritic, absorbed.Metacritic, spec.ResolveProviders.Metacritic)
	if err != nil {
		return domain.RepairMergeAction{}, false, fmt.Errorf("metacritic: %w", err)
	}
	oc, err := mergeOpenCritic(survivor.OpenCritic, absorbed.OpenCritic, spec.ResolveProviders.OpenCritic)
	if err != nil {
		return domain.RepairMergeAction{}, false, fmt.Errorf("opencritic: %w", err)
	}
	hltb, err := mergeHLTB(survivor.HLTB, absorbed.HLTB, spec.ResolveProviders.HLTB)
	if err != nil {
		return domain.RepairMergeAction{}, false, fmt.Errorf("hltb: %w", err)
	}
	langs, err := mergeLanguages(survivor.Languages, absorbed.Languages, spec.ResolveProviders.Languages)
	if err != nil {
		return domain.RepairMergeAction{}, false, fmt.Errorf("languages: %w", err)
	}

	sourceGenres, err := mergeSourceGenres(survivor.SourceGenres, absorbed.SourceGenres)
	if err != nil {
		return domain.RepairMergeAction{}, false, err
	}

	// Если активна именно поглощаемая запись, переносим её актуальные
	// отображаемые метаданные на выжившую карточку.
	display := survivor
	if absorbed.Active && !survivor.Active {
		display = absorbed
	}

	// При подтверждённом слиянии записей с разными названиями сохраняем исходные
	// названия на ОБОИХ SKU независимо от того, какой из них активен сейчас:
	// иначе при следующем переключении на другой SKU sync-dates отклонит старый
	// backfill с ошибкой title changed.
	titlesDiffer := domain.StrictListingTitle(survivor.Title) != domain.StrictListingTitle(absorbed.Title)
	absorbedHistorical := strings.TrimSpace(spec.HistoricalTitle)
	if absorbedHistorical == "" && titlesDiffer {
		absorbedHistorical = absorbed.Title
	}
	survivorHistorical := strings.TrimSpace(spec.SurvivorHistoricalTitle)
	if survivorHistorical == "" && titlesDiffer {
		survivorHistorical = survivor.Title
	}
	if survivorHistorical != "" {
		if existingHist := plannedHistorical[survivorID]; existingHist != "" && existingHist != survivorHistorical {
			return domain.RepairMergeAction{}, false, fmt.Errorf(
				"конфликт historical_title для survivor %q: сохранено %q, указано %q",
				survivorID, existingHist, survivorHistorical,
			)
		}
	}

	return domain.RepairMergeAction{
		SurvivorID:   survivorID,
		AbsorbedID:   absorbedID,
		ConceptID:    conceptID,
		Title:        display.Title,
		TitleEn:      display.TitleEn,
		ReleaseYear:  display.ReleaseYear,
		Platforms:    domain.MergePlatforms(survivor.Platforms, absorbed.Platforms),
		ImageURL:     display.ImageURL,
		StoreURL:     display.StoreURL,
		Active:       survivor.Active || absorbed.Active,
		Metacritic:   mc,
		OpenCritic:   oc,
		HLTB:         hltb,
		Languages:    langs,
		Genres:       dedupePreserveOrder(append(append([]string(nil), survivor.Genres...), absorbed.Genres...)),
		SourceGenres: sourceGenres,
		Stitches:     stitches,
		AbsorbedAlias: domain.CatalogAliasBinding{
			ProductID:       absorbedID,
			GameID:          survivorID,
			HistoricalTitle: absorbedHistorical,
		},
		SurvivorAlias: domain.CatalogAliasBinding{
			ProductID:       survivorID,
			GameID:          survivorID,
			HistoricalTitle: survivorHistorical,
		},
	}, false, nil
}

func planSinglePrebind(
	spec domain.CatalogPrebindAliasSpec,
	state domain.RepairInspectState,
	plannedAliases map[string]string,
	plannedConcepts map[string]string,
	plannedHistorical map[string]string,
	absorbedGames map[string]bool,
) (domain.RepairPrebindAction, bool, error) {
	gameID := strings.TrimSpace(spec.GameID)
	productID := strings.TrimSpace(spec.ProductID)
	conceptID := domain.NormalizeConceptID(spec.ConceptID)
	if gameID == "" || productID == "" || gameID == productID {
		return domain.RepairPrebindAction{}, false, fmt.Errorf("требуются различные непустые game_id и product_id")
	}
	if conceptID == "" {
		return domain.RepairPrebindAction{}, false, fmt.Errorf("требуется положительный десятичный concept_id")
	}
	if absorbedGames[gameID] {
		return domain.RepairPrebindAction{}, false, fmt.Errorf("игра %q поглощается в этом же манифесте; привязывайте к survivor", gameID)
	}
	if _, exists := state.Games[gameID]; !exists {
		return domain.RepairPrebindAction{}, false, fmt.Errorf("игра %q не найдена", gameID)
	}
	if got := plannedConcepts[gameID]; got != "" && got != conceptID {
		return domain.RepairPrebindAction{}, false, fmt.Errorf("у игры %q concept_id=%q, ожидали %q", gameID, got, conceptID)
	}
	if _, productRowExists := state.Games[productID]; productRowExists {
		return domain.RepairPrebindAction{}, false, fmt.Errorf("product_id %q уже существует как отдельная игра; используйте merge", productID)
	}
	historicalTitle := strings.TrimSpace(spec.HistoricalTitle)
	if historicalTitle != "" {
		if existingHist := plannedHistorical[gameID]; existingHist != "" && existingHist != historicalTitle {
			return domain.RepairPrebindAction{}, false, fmt.Errorf(
				"конфликт historical_title для игры %q: уже задано %q, указано %q",
				gameID, existingHist, historicalTitle,
			)
		}
	}
	if mapped, ok := plannedAliases[productID]; ok {
		if mapped == gameID {
			if historicalTitle != "" && plannedHistorical[gameID] != historicalTitle {
				return domain.RepairPrebindAction{}, false, fmt.Errorf("алиас %q уже привязан к %q, но historical_title на %q отличается", productID, gameID, gameID)
			}
			return domain.RepairPrebindAction{}, true, nil
		}
		return domain.RepairPrebindAction{}, false, fmt.Errorf("product_id %q уже привязан к %q", productID, mapped)
	}

	// При prebind историческое название относится к исходному каноническому
	// product_id (game_id), который может фигурировать в catalog_dates_backfill.json
	// до того, как новый SKU переименует карточку при следующем sync.
	var gameSelfAlias *domain.CatalogAliasBinding
	if historicalTitle != "" {
		gameSelfAlias = &domain.CatalogAliasBinding{
			ProductID:       gameID,
			GameID:          gameID,
			HistoricalTitle: historicalTitle,
		}
	}
	return domain.RepairPrebindAction{
		Alias: domain.CatalogAliasBinding{
			ProductID: productID,
			GameID:    gameID,
		},
		GameSelfAlias: gameSelfAlias,
		ConceptID:     conceptID,
	}, false, nil
}

func verifyAlreadyStitched(
	survivor domain.RepairGameRecord,
	state domain.RepairInspectState,
	specs []domain.CatalogMembershipStitchSpec,
) error {
	if len(specs) == 0 {
		return nil
	}
	allMemberships := make(map[int64]string)
	for gameID, game := range state.Games {
		for _, m := range game.Memberships {
			allMemberships[m.ID] = gameID
		}
	}
	survivorMemberships := make(map[int64]bool, len(survivor.Memberships))
	for _, m := range survivor.Memberships {
		survivorMemberships[m.ID] = true
	}

	deletedBySpecs := make(map[int64]bool, len(specs))
	for _, s := range specs {
		if s.EarlierID <= 0 || s.LaterID <= 0 || s.EarlierID == s.LaterID {
			return fmt.Errorf("некорректная пара периодов %d -> %d", s.EarlierID, s.LaterID)
		}
		if owner, exists := allMemberships[s.LaterID]; exists {
			if owner == survivor.ID {
				return fmt.Errorf("период %d ещё не склеен с %d", s.LaterID, s.EarlierID)
			}
			return fmt.Errorf("период %d принадлежит другой игре %q, а не %q", s.LaterID, owner, survivor.ID)
		}
		deletedBySpecs[s.LaterID] = true
	}

	// Каждый итоговый (не поглощённый другой склейкой цепочки) earlier_id обязан
	// существовать у survivor.
	for _, s := range specs {
		if deletedBySpecs[s.EarlierID] {
			continue
		}
		if !survivorMemberships[s.EarlierID] {
			return fmt.Errorf("итоговый период %d не найден у survivor %q", s.EarlierID, survivor.ID)
		}
	}
	return nil
}

func checkNoOverlappingMemberships(left, right []domain.CatalogMembershipRecord) error {
	for _, a := range left {
		for _, b := range right {
			if membershipsOverlap(a, b) {
				return fmt.Errorf(
					"обнаружены пересекающиеся периоды присутствия %d (%s) и %d (%s)",
					a.ID, a.GameID, b.ID, b.GameID,
				)
			}
		}
	}
	return nil
}

func membershipsOverlap(a, b domain.CatalogMembershipRecord) bool {
	// Две одновременно открытые записи - одновременное присутствие в каталоге.
	if a.RemovedOn == nil && b.RemovedOn == nil {
		return true
	}
	aStart, aEnd := a.FirstSeenAt.UTC(), a.LastSeenAt.UTC()
	bStart, bEnd := b.FirstSeenAt.UTC(), b.LastSeenAt.UTC()
	if a.RemovedOn == nil {
		return !bEnd.Before(aStart)
	}
	if b.RemovedOn == nil {
		return !aEnd.Before(bStart)
	}
	// Границы включительные: два закрытых периода с совпадающим единственным
	// timestamp наблюдения (first_seen_at == last_seen_at) пересекаются.
	return !aEnd.Before(bStart) && !bEnd.Before(aStart)
}

func planMembershipStitches(
	survivor, absorbed domain.RepairGameRecord,
	specs []domain.CatalogMembershipStitchSpec,
) ([]domain.RepairMembershipStitchPlan, error) {
	byID := make(map[int64]domain.CatalogMembershipRecord, len(survivor.Memberships)+len(absorbed.Memberships))
	for _, m := range survivor.Memberships {
		byID[m.ID] = m
	}
	for _, m := range absorbed.Memberships {
		byID[m.ID] = m
	}

	deleted := make(map[int64]bool)
	plans := make([]domain.RepairMembershipStitchPlan, 0, len(specs))

	for _, spec := range specs {
		if spec.EarlierID <= 0 || spec.LaterID <= 0 || spec.EarlierID == spec.LaterID {
			return nil, fmt.Errorf("некорректная пара периодов %d -> %d", spec.EarlierID, spec.LaterID)
		}
		if deleted[spec.EarlierID] || deleted[spec.LaterID] {
			return nil, fmt.Errorf("период %d или %d уже поглощён предыдущей склейкой", spec.EarlierID, spec.LaterID)
		}
		earlier, okE := byID[spec.EarlierID]
		later, okL := byID[spec.LaterID]
		if !okE || !okL {
			return nil, fmt.Errorf("период %d или %d не принадлежит паре (%s, %s)", spec.EarlierID, spec.LaterID, survivor.ID, absorbed.ID)
		}
		if earlier.RemovedOn == nil {
			return nil, fmt.Errorf("ранний период %d не закрыт (removed_on IS NULL)", earlier.ID)
		}
		if !earlier.LastSeenAt.UTC().Before(later.FirstSeenAt.UTC()) {
			return nil, fmt.Errorf("период %d перекрывается или не предшествует %d по времени наблюдения", earlier.ID, later.ID)
		}
		if !spec.AllowGap {
			removedDay := utcDate(*earlier.RemovedOn)
			laterStartDay := utcDate(later.FirstSeenAt)
			if !removedDay.Equal(laterStartDay) {
				return nil, fmt.Errorf(
					"разрыв между %d (removed_on=%s) и %d (first_seen_at=%s): укажите allow_gap только для подтверждённого сбоя фида",
					earlier.ID,
					removedDay.Format("2006-01-02"),
					later.ID,
					laterStartDay.Format("2006-01-02"),
				)
			}
		}
		if err := checkProvenanceConflict(earlier, later, spec.AllowDropLaterProvenance); err != nil {
			return nil, err
		}

		// Сохраняем ID, first_seen_at и исходный added_on/source/url раннего
		// периода (включая NULL для исходного снимка), а закрытие и last_seen_at
		// берём от позднего периода.
		stitched := earlier
		stitched.LastSeenAt = later.LastSeenAt
		stitched.RemovedOn = later.RemovedOn

		// Разрешаем склейку только соседних периодов: объединённый интервал не
		// должен накрывать ни один промежуточный период.
		for _, other := range byID {
			if other.ID == earlier.ID || other.ID == later.ID {
				continue
			}
			if membershipsOverlap(stitched, other) {
				return nil, fmt.Errorf(
					"склейка периодов %d и %d перекрывает промежуточный период %d",
					earlier.ID,
					later.ID,
					other.ID,
				)
			}
		}

		byID[earlier.ID] = stitched
		delete(byID, later.ID)
		deleted[later.ID] = true

		plans = append(plans, domain.RepairMembershipStitchPlan{
			KeepID:         earlier.ID,
			DeleteID:       later.ID,
			NewLastSeenAt:  stitched.LastSeenAt,
			NewRemovedOn:   stitched.RemovedOn,
			NewAddedOn:     stitched.AddedOn,
			NewAddedSource: stitched.AddedOnSource,
			NewSourceURL:   stitched.SourceURL,
		})
	}

	remaining := make([]domain.CatalogMembershipRecord, 0, len(byID))
	openCount := 0
	for _, m := range byID {
		if m.RemovedOn == nil {
			openCount++
		}
		remaining = append(remaining, m)
	}
	if openCount > 1 {
		return nil, fmt.Errorf("после слияния остаётся %d открытых периодов присутствия (допускается максимум 1)", openCount)
	}
	sort.Slice(remaining, func(i, j int) bool { return remaining[i].ID < remaining[j].ID })
	for i := 0; i < len(remaining); i++ {
		for j := i + 1; j < len(remaining); j++ {
			if membershipsOverlap(remaining[i], remaining[j]) {
				return nil, fmt.Errorf(
					"после склейки пересекаются итоговые периоды %d и %d",
					remaining[i].ID,
					remaining[j].ID,
				)
			}
		}
	}
	return plans, nil
}

func checkProvenanceConflict(earlier, later domain.CatalogMembershipRecord, allowDropLater bool) error {
	isTrusted := func(source string) bool {
		return source == "verified" || source == "announcement"
	}
	if !isTrusted(later.AddedOnSource) {
		return nil
	}
	if !isTrusted(earlier.AddedOnSource) {
		if allowDropLater {
			return nil
		}
		return fmt.Errorf(
			"склейка потеряет подтверждённый источник позднего периода %d (%s, %q); укажите allow_drop_later_provenance=true после проверки",
			later.ID, later.AddedOnSource, later.SourceURL,
		)
	}
	sameDate := (earlier.AddedOn == nil && later.AddedOn == nil) ||
		(earlier.AddedOn != nil && later.AddedOn != nil && utcDate(*earlier.AddedOn).Equal(utcDate(*later.AddedOn)))
	if !sameDate || earlier.SourceURL != later.SourceURL {
		return fmt.Errorf(
			"конфликт подтверждённых дат между периодами %d (%s, %q) и %d (%s, %q)",
			earlier.ID, earlier.AddedOnSource, earlier.SourceURL,
			later.ID, later.AddedOnSource, later.SourceURL,
		)
	}
	return nil
}

func repairEffectiveConcept(game domain.RepairGameRecord) string {
	if norm := domain.NormalizeConceptID(game.ConceptID); norm != "" {
		return norm
	}
	return domain.ExtractConceptID(game.StoreURL)
}

func detectGroupProviderConflicts(games []domain.RepairGameRecord) []string {
	var conflicts []string
	for i := 0; i < len(games); i++ {
		for j := i + 1; j < len(games); j++ {
			a, b := games[i], games[j]
			if _, err := mergeMetacritic(a.Metacritic, b.Metacritic, ""); err != nil {
				conflicts = append(conflicts, fmt.Sprintf("%s vs %s metacritic: %v", a.ID, b.ID, err))
			}
			if _, err := mergeOpenCritic(a.OpenCritic, b.OpenCritic, ""); err != nil {
				conflicts = append(conflicts, fmt.Sprintf("%s vs %s opencritic: %v", a.ID, b.ID, err))
			}
			if _, err := mergeHLTB(a.HLTB, b.HLTB, ""); err != nil {
				conflicts = append(conflicts, fmt.Sprintf("%s vs %s hltb: %v", a.ID, b.ID, err))
			}
			if _, err := mergeLanguages(a.Languages, b.Languages, ""); err != nil {
				conflicts = append(conflicts, fmt.Sprintf("%s vs %s languages: %v", a.ID, b.ID, err))
			}
		}
	}
	return conflicts
}

func mergeMetacritic(surv, abs domain.MetacriticRecord, choice string) (domain.MetacriticRecord, error) {
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case "survivor":
		return surv, nil
	case "absorbed":
		return abs, nil
	case "":
	default:
		return domain.MetacriticRecord{}, fmt.Errorf("неизвестное значение resolve_providers %q", choice)
	}

	sPop := surv.Score != nil || surv.UserScore != nil || surv.URL != nil
	aPop := abs.Score != nil || abs.UserScore != nil || abs.URL != nil
	if !sPop && !aPop {
		return newerTimeChoice(surv, surv.CheckedAt, abs, abs.CheckedAt), nil
	}
	if sPop && !aPop {
		return surv, nil
	}
	if aPop && !sPop {
		return abs, nil
	}
	if diffNonNilString(surv.URL, abs.URL) {
		return domain.MetacriticRecord{}, fmt.Errorf("разные metacritic_url (%q vs %q); укажите resolve_providers.metacritic", *surv.URL, *abs.URL)
	}
	chosenAbs := isAbsorbedNewer(surv.CheckedAt, abs.CheckedAt)
	if dropsPopulatedField(chosenAbs,
		surv.Score != nil, abs.Score != nil,
		surv.UserScore != nil, abs.UserScore != nil,
		surv.UserCount != nil, abs.UserCount != nil,
		surv.URL != nil, abs.URL != nil,
	) {
		return domain.MetacriticRecord{}, fmt.Errorf("выбор более свежей записи Metacritic потеряет часть полей другой стороны; укажите resolve_providers.metacritic")
	}
	if chosenAbs {
		return abs, nil
	}
	return surv, nil
}

func mergeOpenCritic(surv, abs domain.OpenCriticRecord, choice string) (domain.OpenCriticRecord, error) {
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case "survivor":
		return surv, nil
	case "absorbed":
		return abs, nil
	case "":
	default:
		return domain.OpenCriticRecord{}, fmt.Errorf("неизвестное значение resolve_providers %q", choice)
	}

	sPop := surv.Score != nil || surv.ID != nil || surv.PlayerScore != nil || surv.URL != nil
	aPop := abs.Score != nil || abs.ID != nil || abs.PlayerScore != nil || abs.URL != nil
	if !sPop && !aPop {
		return newerTimeChoice(surv, surv.CheckedAt, abs, abs.CheckedAt), nil
	}
	if sPop && !aPop {
		return surv, nil
	}
	if aPop && !sPop {
		return abs, nil
	}
	if diffNonNilInt64(surv.ID, abs.ID) {
		return domain.OpenCriticRecord{}, fmt.Errorf("разные opencritic_id (%d vs %d); укажите resolve_providers.opencritic", *surv.ID, *abs.ID)
	}
	if diffNonNilString(surv.URL, abs.URL) {
		return domain.OpenCriticRecord{}, fmt.Errorf("разные opencritic_url (%q vs %q); укажите resolve_providers.opencritic", *surv.URL, *abs.URL)
	}
	chosenAbs := isAbsorbedNewer(surv.CheckedAt, abs.CheckedAt)
	if dropsPopulatedField(chosenAbs,
		surv.Score != nil, abs.Score != nil,
		surv.ID != nil, abs.ID != nil,
		surv.PlayerScore != nil, abs.PlayerScore != nil,
		surv.PlayerCount != nil, abs.PlayerCount != nil,
		surv.URL != nil, abs.URL != nil,
	) {
		return domain.OpenCriticRecord{}, fmt.Errorf("выбор более свежей записи OpenCritic потеряет часть полей другой стороны; укажите resolve_providers.opencritic")
	}
	if chosenAbs {
		return abs, nil
	}
	return surv, nil
}

func mergeHLTB(surv, abs domain.HLTBRecord, choice string) (domain.HLTBRecord, error) {
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case "survivor":
		return surv, nil
	case "absorbed":
		return abs, nil
	case "":
	default:
		return domain.HLTBRecord{}, fmt.Errorf("неизвестное значение resolve_providers %q", choice)
	}

	sPop := surv.MainExtra != nil || surv.Rating != nil || surv.ID != nil || surv.URL != nil
	aPop := abs.MainExtra != nil || abs.Rating != nil || abs.ID != nil || abs.URL != nil
	if !sPop && !aPop {
		return newerTimeChoice(surv, surv.CheckedAt, abs, abs.CheckedAt), nil
	}
	if sPop && !aPop {
		return surv, nil
	}
	if aPop && !sPop {
		return abs, nil
	}
	if diffNonNilInt64(surv.ID, abs.ID) {
		return domain.HLTBRecord{}, fmt.Errorf("разные hltb_id (%d vs %d); укажите resolve_providers.hltb", *surv.ID, *abs.ID)
	}
	if diffNonNilString(surv.URL, abs.URL) {
		return domain.HLTBRecord{}, fmt.Errorf("разные hltb_url (%q vs %q); укажите resolve_providers.hltb", *surv.URL, *abs.URL)
	}
	chosenAbs := isAbsorbedNewer(surv.CheckedAt, abs.CheckedAt)
	if dropsPopulatedField(chosenAbs,
		surv.MainExtra != nil, abs.MainExtra != nil,
		surv.Rating != nil, abs.Rating != nil,
		surv.ID != nil, abs.ID != nil,
		surv.URL != nil, abs.URL != nil,
	) {
		return domain.HLTBRecord{}, fmt.Errorf("выбор более свежей записи HLTB потеряет часть полей другой стороны; укажите resolve_providers.hltb")
	}
	if chosenAbs {
		return abs, nil
	}
	return surv, nil
}

func mergeLanguages(surv, abs domain.LanguagesRecord, choice string) (domain.LanguagesRecord, error) {
	switch strings.ToLower(strings.TrimSpace(choice)) {
	case "survivor":
		return surv, nil
	case "absorbed":
		return abs, nil
	case "":
	default:
		return domain.LanguagesRecord{}, fmt.Errorf("неизвестное значение resolve_providers %q", choice)
	}

	sFetched := surv.SpokenRaw != nil || surv.ScreenRaw != nil || surv.CheckedAt != nil
	aFetched := abs.SpokenRaw != nil || abs.ScreenRaw != nil || abs.CheckedAt != nil
	if !sFetched && !aFetched {
		return surv, nil
	}
	if sFetched && !aFetched {
		return surv, nil
	}
	if aFetched && !sFetched {
		return abs, nil
	}
	sHasData := hasLanguageItems(surv.SpokenRaw) || hasLanguageItems(surv.ScreenRaw)
	aHasData := hasLanguageItems(abs.SpokenRaw) || hasLanguageItems(abs.ScreenRaw)
	if sHasData && !aHasData {
		return surv, nil
	}
	if aHasData && !sHasData {
		return abs, nil
	}
	chosenAbs := isAbsorbedNewer(surv.CheckedAt, abs.CheckedAt)
	if dropsPopulatedField(chosenAbs,
		hasLanguageItems(surv.SpokenRaw), hasLanguageItems(abs.SpokenRaw),
		hasLanguageItems(surv.ScreenRaw), hasLanguageItems(abs.ScreenRaw),
	) {
		return domain.LanguagesRecord{}, fmt.Errorf("выбор более свежей записи языков потеряет часть полей другой стороны; укажите resolve_providers.languages")
	}
	if chosenAbs {
		return abs, nil
	}
	return surv, nil
}

func hasLanguageItems(raw *string) bool {
	if raw == nil {
		return false
	}
	trimmed := strings.TrimSpace(*raw)
	return trimmed != "" && trimmed != "[]" && trimmed != "null"
}

func isAbsorbedNewer(survAt, absAt *time.Time) bool {
	return absAt != nil && (survAt == nil || absAt.After(*survAt))
}

func newerTimeChoice[T any](surv T, survAt *time.Time, abs T, absAt *time.Time) T {
	if isAbsorbedNewer(survAt, absAt) {
		return abs
	}
	return surv
}

func diffNonNilString(a, b *string) bool {
	return a != nil && b != nil && strings.TrimSpace(*a) != "" && strings.TrimSpace(*b) != "" && *a != *b
}

func diffNonNilInt64(a, b *int64) bool {
	return a != nil && b != nil && *a != *b
}

// dropsPopulatedField возвращает true, если у НЕвыбранной стороны есть хотя бы
// одно заполненное поле, отсутствующее у выбранной.
func dropsPopulatedField(chosenAbsorbed bool, pairs ...bool) bool {
	for i := 0; i+1 < len(pairs); i += 2 {
		survHas, absHas := pairs[i], pairs[i+1]
		if chosenAbsorbed && survHas && !absHas {
			return true
		}
		if !chosenAbsorbed && absHas && !survHas {
			return true
		}
	}
	return false
}

func mergeSourceGenres(surv, abs []domain.RepairSourceGenre) ([]domain.RepairSourceGenre, error) {
	type key struct {
		source string
		genre  string
	}
	merged := make(map[key]domain.RepairSourceGenre, len(surv)+len(abs))
	for _, g := range surv {
		merged[key{source: g.Source, genre: g.Genre}] = g
	}
	for _, g := range abs {
		k := key{source: g.Source, genre: g.Genre}
		existing, exists := merged[k]
		if !exists {
			merged[k] = g
			continue
		}
		if existing.SourceID != nil && g.SourceID != nil && *existing.SourceID != *g.SourceID {
			return nil, fmt.Errorf(
				"конфликт source_genre_id для (%s, %s): %d vs %d",
				g.Source, g.Genre, *existing.SourceID, *g.SourceID,
			)
		}
		if existing.SourceID == nil && g.SourceID != nil {
			existing.SourceID = g.SourceID
			merged[k] = existing
		}
	}
	out := make([]domain.RepairSourceGenre, 0, len(merged))
	for _, g := range merged {
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].Genre < out[j].Genre
	})
	return out, nil
}
