package consolidate

import (
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

func TestWithdrawnFactsAreGroundedAndTargeted(t *testing.T) {
	m := store.EmptyTimelineState().Memory
	batch := []store.PendingRecord{{ID: "r-fri", Text: "周五发布"}, {ID: "r-thu", Text: "改为周四，原周五安排已作废"}, {ID: "r-cancel", Text: "撤回周四的安排，新时间待定"}}
	reply := `{"facts":[
		{"key":"发版日","value":"周五","date":"2026/12/01","records":["r0"]},
		{"key":"发版日","value":"周四","date":"2026/12/02","records":["r1"]},
		{"key":"发版日","value":"周四","withdrawn":true,"date":"2026/12/03","records":["r2"]},
		{"key":"撤错","value":"周四","withdrawn":true,"records":["r2","r999"]},
		{"key":"未确认","value":"周四","withdrawn":true,"conflict":true,"records":["r2"]},
		{"key":"无依据","value":"周二"},
		{"key":"状态","value":"已取消","records":["r2"]}]}`
	if err := applyReplyWith(&m, batch, reply, true, ""); err != nil {
		t.Fatal(err)
	}
	chain := m.Facts["发版日"]
	if len(m.FactOrder) != 2 || len(chain) != 3 || chain[2].WithdrawalTarget() != "周四" || chain[2].Records[0] != "r-cancel" || store.CurrentFactIndex(chain) != -1 {
		t.Fatalf("unexpected evidence %+v", m)
	}
	if latestText("发版日", chain) != "发版日" || latestText("状态", m.Facts["状态"]) != "状态: 已取消" || !strings.Contains(ValueText(nil, "发版日", chain), "[withdrawn]") {
		t.Fatal("linker presented a withdrawal as current")
	}
	out := formatConsolidationMemory(Consolidation{}, m)
	values := out.Facts[0].Values
	if values[1].Supersedes != 0 || values[2].Supersedes != 1 || !values[2].Withdrawn {
		t.Fatal(values)
	}
}
