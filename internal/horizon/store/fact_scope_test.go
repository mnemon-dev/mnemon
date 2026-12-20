package store

import (
	"reflect"
	"testing"
)

func TestFactWithdrawalHasATargetAndDoesNotResurrect(t *testing.T) {
	yes, no := true, false
	base := FactValue{Value: "周五", Date: "2026-12-11", Records: []string{"r1"}}
	thu := FactValue{Value: "周四", Date: "2026-12-12", Records: []string{"r2"}, Withdrawn: &no}
	cancel := FactValue{Value: "周四", Date: "2026-12-13", Records: []string{"r3"}, Withdrawn: &yes}
	state := EmptyTimelineState()
	expect := map[string]string{}
	add := func(key, want string, values ...FactValue) {
		state.Memory.FactOrder = append(state.Memory.FactOrder, key)
		state.Memory.Facts[key] = values
		expect[key] = want
	}
	for _, value := range []string{"周四（原周五安排已作废）", "周四（未作废）", "已取消", "Order not cancelled", "Thursday (Friday cancelled)", "deprecatedCode"} {
		add("literal "+value, value, base, FactValue{Value: value, Date: thu.Date, Records: thu.Records})
	}
	add("old exact tag", "周五", base, FactValue{Value: "周四（已作废）", Date: thu.Date, Records: thu.Records})
	add("old same value", "", base, FactValue{Value: "周五（已作废）", Date: thu.Date, Records: thu.Records})
	add("typed literal", "周四（已作废）", base, FactValue{Value: "周四（已作废）", Date: thu.Date, Records: thu.Records, Withdrawn: &no})
	add("unrelated withdrawal", base.Value, base, cancel)
	add("withdraw current", "", base, thu, cancel)
	add("late arrival", "", cancel, base, thu)
	add("reschedule", "周四", base, thu, cancel, FactValue{Value: thu.Value, Date: "2026-12-14", Records: []string{"r4"}, Withdrawn: &no})
	add("same day", "", base, thu, FactValue{Value: thu.Value, Date: thu.Date, Records: []string{"r3"}, Withdrawn: &yes})
	add("same evidence", "周四", base, thu, thu)
	replacement := "由原来的 36 小时，改为 48 小时，原规格不再有效，另行公布详细参数和供货时间。"
	add("whole correction", replacement, FactValue{Value: "36 小时", Date: base.Date, Records: base.Records}, FactValue{Value: replacement, Date: thu.Date, Records: thu.Records, Withdrawn: &no})
	ctx := t.Context()
	dir := t.TempDir()
	st, err := OpenUnified(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ov, err := OpenOverlay(OverlayPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.BindIdentities(Scope{}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ov.SaveTimelines(ctx, Scope{}, "", state); err != nil {
		t.Fatal(err)
	}
	ov.Close()
	ov, err = OpenOverlay(OverlayPath(dir), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ov.Close()
	restored, token, err := ov.LoadTimelines(ctx, Scope{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(state.Memory.Facts, restored.Memory.Facts) {
		t.Fatal("timeline lost original order, evidence, or withdrawal state")
	}
	if _, err := ov.SaveTimelines(ctx, Scope{}, token, restored); err != nil {
		t.Fatal(err)
	}
	for key, want := range expect {
		facts := NormalizeFactValueChain(restored.Memory.Facts[key])
		at := CurrentFactIndex(facts)
		if at < 0 && want != "" || at >= 0 && facts[at].Value != want {
			t.Errorf("%s index=%d want %q", key, at, want)
		}
		var count, active int
		var value string
		err := st.readDB().QueryRowContext(ctx, `SELECT count(*),sum(status='confirmed'),coalesce(max(CASE WHEN status='confirmed' THEN value END),'') FROM hz_facts WHERE key=?`, key).Scan(&count, &active, &value)
		if err != nil || count != len(facts) || active > 1 || value != want {
			t.Errorf("%s count=%d active=%d value=%q want=%q err=%v", key, count, active, value, want, err)
		}
	}
	var evidence int
	if err := st.readDB().QueryRowContext(ctx, `SELECT count(*) FROM hz_evidence e JOIN hz_facts f ON e.target_id=f.fact_id WHERE f.key='withdraw current' AND e.chunk_id='r3' AND f.status='superseded'`).Scan(&evidence); err != nil || evidence != 1 {
		t.Fatalf("withdrawal evidence=%d err=%v", evidence, err)
	}
}
