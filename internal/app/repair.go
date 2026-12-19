package app

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/lutersergei/ps-plus-catalog/internal/adapters/sqlite"
	"github.com/lutersergei/ps-plus-catalog/internal/domain"
	"github.com/lutersergei/ps-plus-catalog/internal/services"
)

func runRepairCatalogIdentities(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("repair-catalog-identities", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db", "ps-extra.db", "путь к файлу SQLite")
	applyPath := flags.String("apply", "", "путь к проверенному JSON-манифесту ремонта (без флага - только отчёт read-only)")
	if err := parseFlags(flags, args); err != nil {
		return err
	}

	ctx, stop := commandContext()
	defer stop()

	if strings.TrimSpace(*applyPath) == "" {
		db, err := sqlite.OpenReadOnly(ctx, *dbPath)
		if err != nil {
			return err
		}
		defer db.Close()
		repository := sqlite.NewRepository(db)
		state, err := repository.InspectCatalogIdentities(ctx)
		if err != nil {
			return err
		}
		report := services.BuildCatalogIdentityRepairReport(state)
		printRepairReport(stdout, report)
		return nil
	}

	raw, err := os.ReadFile(*applyPath)
	if err != nil {
		return fmt.Errorf("прочитать манифест ремонта: %w", err)
	}
	manifest, err := services.ParseCatalogIdentityRepairManifest(raw)
	if err != nil {
		return err
	}

	db, err := sqlite.Open(ctx, *dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	repository := sqlite.NewRepository(db)
	result, err := repository.ApplyCatalogIdentityRepair(ctx, func(state domain.RepairInspectState) (domain.RepairExecutionPlan, error) {
		return services.PlanCatalogIdentityRepair(manifest, state)
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "применено слияний: %d (пропущено как уже применённые: %d)\n", result.AppliedMerges, result.SkippedMerges)
	fmt.Fprintf(stdout, "применено предпривязок алиасов: %d (пропущено: %d)\n", result.AppliedPrebinds, result.SkippedPrebinds)
	fmt.Fprintf(stdout, "склеено периодов присутствия: %d, перенесено избранного: %d\n", result.StitchedMemberships, result.MovedFavorites)
	return nil
}

func printRepairReport(out io.Writer, report domain.RepairReport) {
	fmt.Fprintf(out, "Групп с общим concept_id (>= 2 записей): %d\n", len(report.Groups))
	for _, group := range report.Groups {
		fmt.Fprintf(out, "\nconcept_id=%s (%d записей):\n", group.ConceptID, len(group.Games))
		for _, g := range group.Games {
			fmt.Fprintf(out, "  - id=%s active=%v title=%q title_en=%q platforms=[%s] favs=%d url=%s\n",
				g.ID, g.Active, g.Title, g.TitleEn, strings.Join(g.Platforms, ", "), g.FavoriteCount, g.StoreURL)
			for _, m := range g.Memberships {
				added := "NULL"
				if m.AddedOn != nil {
					added = m.AddedOn.UTC().Format("2006-01-02")
				}
				removed := "OPEN"
				if m.RemovedOn != nil {
					removed = m.RemovedOn.UTC().Format("2006-01-02")
				}
				fmt.Fprintf(out, "      membership #%d: added=%s (%s) removed=%s first_seen=%s last_seen=%s url=%s\n",
					m.ID, added, m.AddedOnSource, removed,
					m.FirstSeenAt.UTC().Format("2006-01-02T15:04:05Z"),
					m.LastSeenAt.UTC().Format("2006-01-02T15:04:05Z"),
					m.SourceURL)
			}
		}
		for _, conflict := range group.ProviderConflicts {
			fmt.Fprintf(out, "  ! конфликт провайдера: %s\n", conflict)
		}
	}

	fmt.Fprintf(out, "\nИгр с несколькими периодами присутствия: %d\n", len(report.MultiIntervalGames))
	for _, g := range report.MultiIntervalGames {
		fmt.Fprintf(out, "  - id=%s active=%v title=%q periods=%d\n", g.ID, g.Active, g.Title, len(g.Memberships))
		for _, m := range g.Memberships {
			added := "NULL"
			if m.AddedOn != nil {
				added = m.AddedOn.UTC().Format("2006-01-02")
			}
			removed := "OPEN"
			if m.RemovedOn != nil {
				removed = m.RemovedOn.UTC().Format("2006-01-02")
			}
			fmt.Fprintf(out, "      membership #%d: added=%s (%s) removed=%s first_seen=%s last_seen=%s\n",
				m.ID, added, m.AddedOnSource, removed,
				m.FirstSeenAt.UTC().Format("2006-01-02T15:04:05Z"),
				m.LastSeenAt.UTC().Format("2006-01-02T15:04:05Z"))
		}
	}
}
