//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/fwissem/opengpuaas/internal/controller"
	"github.com/fwissem/opengpuaas/internal/inventory"
)

// tableAccept asks the API server for the Table `oc get` prints.
const tableAccept = "application/json;as=Table;v=v1;g=meta.k8s.io"

// gpuPoolRow is one row of the gpupools Table, by column name.
type gpuPoolRow map[string]any

// tableRows reads the Table of a collection the way `oc get -o wide` does and
// returns its rows by object name, each by column name, and the priority of
// each column (0 shows by default). Priority 1 columns are part of the Table;
// the client decides to show them.
func tableRows(ctx context.Context, path string) (map[string]gpuPoolRow, map[string]int32, error) {
	raw, err := discover.RESTClient().Get().AbsPath(path).SetHeader("Accept", tableAccept).DoRaw(ctx)
	if err != nil {
		return nil, nil, err
	}
	var table metav1.Table
	if err := json.Unmarshal(raw, &table); err != nil {
		return nil, nil, fmt.Errorf("decode the Table: %w", err)
	}
	priority := map[string]int32{}
	for _, col := range table.ColumnDefinitions {
		priority[col.Name] = col.Priority
	}
	rows := map[string]gpuPoolRow{}
	for _, r := range table.Rows {
		row := gpuPoolRow{}
		for i, col := range table.ColumnDefinitions {
			if i < len(r.Cells) {
				row[col.Name] = r.Cells[i]
			}
		}
		name, _ := row["Name"].(string)
		rows[name] = row
	}
	return rows, priority, nil
}

// gpuPoolTable reads the gpupools Table (see tableRows) by object name.
func gpuPoolTable(ctx context.Context) (map[string]gpuPoolRow, error) {
	rows, _, err := tableRows(ctx, "/apis/opengpuaas.io/v1alpha1/gpupools")
	return rows, err
}

// gpuPoolCardCount counts the cards of a pool from the driver's ResourceSlices, with
// the same inventory the controller uses.
func gpuPoolCardCount(ctx context.Context, pool string) (int, error) {
	var class resourcev1.DeviceClass
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: pool}, &class); err != nil {
		return 0, err
	}
	var slices resourcev1.ResourceSliceList
	if err := k8sClient.List(ctx, &slices); err != nil {
		return 0, err
	}
	p, err := inventory.Build(ctx, &class, controller.DriverName(&class), slices.Items, nil,
		inventory.Options{ProductAttribute: "model", CardAttribute: "uuid"})
	if err != nil {
		return 0, err
	}
	return len(p.Cards), nil
}

// TestGPUPoolsMirrorDriver reads what `oc get gpupools` prints: one row per
// pool, enabled, with the cards and sizes the driver publishes; `-o wide`
// adds the model, the card memory and the DeviceClass.
func TestGPUPoolsMirrorDriver(t *testing.T) {
	t.Parallel()
	requireAssignmentAPI(t)
	for _, want := range []struct {
		pool, model, size string
		cards             int // 0: only that the row equals the slices
	}{
		{"gpu-a.example.com", "SIM-A-80GB", "20Gi", 0},
		{secondPool, secondPoolModel, "40Gi", 0},
		{thirdPool, thirdPoolModel, "80Gi", 2},
	} {
		poll(t, 2*time.Minute, "GPUPool "+want.pool+" mirrors the driver", func(ctx context.Context) (bool, string) {
			rows, err := gpuPoolTable(ctx)
			if err != nil {
				return false, err.Error()
			}
			row, ok := rows[want.pool]
			if !ok {
				return false, fmt.Sprintf("no row %q in %v", want.pool, rows)
			}
			cards, err := gpuPoolCardCount(ctx, want.pool)
			if err != nil {
				return false, err.Error()
			}
			seen := fmt.Sprint(row)
			switch {
			case row["Enabled"] != true:
				return false, seen
			case fmt.Sprint(row["Cards"]) != fmt.Sprint(cards) || cards == 0:
				return false, fmt.Sprintf("cards %v, slices have %d: %s", row["Cards"], cards, seen)
			case want.cards != 0 && cards != want.cards:
				return false, fmt.Sprintf("the slices have %d cards, want %d: %s", cards, want.cards, seen)
			case !strings.Contains(fmt.Sprint(row["Sizes"]), want.size):
				return false, seen
			case row["Model"] != want.model || row["Card memory"] != "80Gi" || row["DeviceClass"] != want.pool:
				return false, seen
			}
			return true, seen
		})
	}
}
