package recover_test

import (
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// R4 and G1 are ONE path: the alias baseline R4 rebuilds from the FUNCTION row is exactly
// what run.ReadAliasBaseline answers (run is not importable from recover: it imports it).
func TestAliasBaselineMatchesRun(t *testing.T) {
	const table, pk, op = "recovery-test", "SERVICE#1#us-east-1#svc#dev", "op-1"
	st, err := store.New(fault.NewDynamoDB(table), table, store.WithClock(func() time.Time { return time.UnixMilli(1_700_000_000_000) }))
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]model.FunctionRow{
		"new alias":                {BlueVersion: ""},
		"low":                      {BlueVersion: "7", TrafficClass: model.TrafficLow},
		"with traffic":             {BlueVersion: "7", TrafficClass: model.TrafficWithTraffic},
		"class not recorded":       {BlueVersion: "7"},
		"unknown class":            {BlueVersion: "7", TrafficClass: "busy"},
		"class without an alias":   {TrafficClass: model.TrafficWithTraffic},
		"unknown class, new alias": {TrafficClass: "busy"},
	}
	i := 0
	for name, row := range rows {
		i++
		key := "fn" + string(rune('a'+i))
		row.Key = model.Key{PK: pk, SK: model.FunctionSK(op, key)}
		row.Classification, row.Revision = model.ClassCodeOnly, 1
		if err := st.Do(t.Context(), store.Create(row)); err != nil {
			t.Fatal(err)
		}
		want, werr := run.ReadAliasBaseline(t.Context(), st, pk, op, key)
		got, gerr := recoverpkg.ReadAliasBaselineOf(t.Context(), st, pk, op, key)
		if werr != nil || gerr != nil {
			t.Fatalf("%s: errors %v / %v", name, werr, gerr)
		}
		if got != want {
			t.Fatalf("%s: rollback reads %+v, G1's reader reads %+v", name, got, want)
		}
	}
}
