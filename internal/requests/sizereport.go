package requests

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// SizeReport answers the build output sizes of the request's newest report,
// alongside the durable size summary of the newest real release before it.
func (s *Service) SizeReport(ctx context.Context, repoID, ref string) (out apigen.ReleaseRequestSizeReportDto, _ error) {
	err := s.readReport(ctx, repoID, ref, func(q *store.Queries, r store.ReleaseRequest, report *apigen.TestReportDto) error {
		out = apigen.ReleaseRequestSizeReportDto{
			Report:     report,
			State:      apigen.SizeReportStateNoReport,
			Producer:   nil,
			Totals:     nil,
			Categories: []apigen.BuildSizeCategoryDto{},
			Entries:    []apigen.BuildSizeEntryDto{},
			Released:   nil,
		}
		if base, err := q.GetReleasedSizeBaseline(ctx, store.GetReleasedSizeBaselineParams{
			RepoID:      r.RepoID,
			NotRequest:  r.ID,
			EndedStates: EndedStates,
		}); err == nil && len(base.SizeSummary) > 0 {
			var sum reports.CompactSizeSummary
			if err := json.Unmarshal(base.SizeSummary, &sum); err != nil {
				return err
			}
			out.Released = &apigen.BuildSizeBaselineDto{
				Request:    base.QualifiedID,
				Version:    base.Version,
				Sha:        base.Sha,
				At:         base.TaggedAt.UTC(),
				Producer:   sum.Producer,
				Totals:     sum.Totals,
				Categories: nonNil(sum.Categories),
				Entries:    nonNil(sum.Entries),
			}
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if report == nil {
			return nil
		}
		data, err := q.GetStepReportSizeData(ctx, r.ID)
		if err != nil {
			return err
		}
		if report.PrunedAt != nil {
			out.State = apigen.SizeReportStatePruned
			if len(data.SizeSummary) > 0 {
				var sum reports.CompactSizeSummary
				if err := json.Unmarshal(data.SizeSummary, &sum); err != nil {
					return err
				}
				producer := sum.Producer
				totals := sum.Totals
				out.Producer = &producer
				out.Totals = &totals
				out.Categories = nonNil(sum.Categories)
			}
			return nil
		}
		var payload apigen.StepReport
		if err := json.Unmarshal(data.Payload, &payload); err != nil {
			return err
		}
		if payload.Sizes == nil {
			out.State = apigen.SizeReportStateNoSizes
			return nil
		}
		sz := payload.Sizes
		producer := sz.Producer
		totals := sz.Totals
		out.State = apigen.SizeReportStateAvailable
		out.Producer = &producer
		out.Totals = &totals
		out.Categories = nonNil(sz.Categories)
		out.Entries = nonNil(sz.Entries)
		for i := range out.Entries {
			out.Entries[i].Inputs = nonNil(out.Entries[i].Inputs)
		}
		return nil
	})
	return out, err
}
