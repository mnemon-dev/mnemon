package retrieve

import (
	"cmp"
	"context"
	"math"
	"slices"
	"time"

	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

const viewOrderTime = "time"

func (a *Agent) timeOrder(ctx context.Context, revision string, records []store.Evidence) ([]store.Evidence, error) {
	ids := []string{}
	for _, record := range records {
		ids = append(ids, record.ID)
	}
	written, err := a.store.Sequence(ctx, revision, ids)
	if err != nil {
		return nil, err
	}
	position := func(id string) int64 {
		if seq, ok := written[id]; ok {
			return seq
		}
		return math.MaxInt64
	}
	out := slices.Clone(records)
	slices.SortFunc(out, func(x, y store.Evidence) int {
		tx, dx := recordTime(x.Date)
		ty, dy := recordTime(y.Date)
		switch {
		case dx != dy && dx:
			return -1
		case dx != dy:
			return 1
		case dx && !tx.Equal(ty):
			return tx.Compare(ty)
		}
		if order := cmp.Compare(position(x.ID), position(y.ID)); order != 0 {
			return order
		}
		return cmp.Compare(x.ID, y.ID)
	})
	return out, nil
}

func recordTime(date string) (at time.Time, ok bool) {
	for _, layout := range []string{time.RFC3339Nano, time.DateOnly} {
		if at, err := time.Parse(layout, date); err == nil {
			return at, true
		}
	}
	return time.Time{}, false
}

func (r *simpleRun) orderView(ctx context.Context, v View) (View, error) {
	if r.agent.config.View.Order != viewOrderTime {
		return v, nil
	}
	ranked := []string{}
	for _, record := range v.Records {
		ranked = append(ranked, record.ID)
	}
	ordered, err := r.agent.timeOrder(ctx, r.revision, v.Records)
	if err != nil {
		if ctx.Err() != nil {
			return View{}, ctx.Err()
		}
		r.degrade("order")
		v.Stats.Degraded = r.statsNow().Degraded
		return v, nil
	}
	v.Records, v.RankOrder = ordered, ranked
	return v, nil
}

func (a *Agent) OrderRecords(ctx context.Context, revision string, records []store.Evidence) ([]store.Evidence, error) {
	if a.config.View == nil || a.config.View.Order != viewOrderTime {
		return records, nil
	}
	return a.timeOrder(ctx, revision, records)
}
