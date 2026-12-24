package usage

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCardNumbers(t *testing.T) {
	now := time.Unix(10000, 0)
	cards := map[string]string{"GPU-a": "0000:0a:00.0", "GPU-b": "0001:02:00.0"}
	row := func(uuid, pci, index, ts string) string {
		return sample(fmt.Sprintf(`{"hostname":"node-a","UUID":%q,"pci_bus_id":%q,"gpu":%q}`, uuid, pci, index), ts)
	}
	a := row("GPU-a", "00000000:0A:00.0", "0", "9999")
	b := row("GPU-b", "00000001:02:00.0", "1", "9998")
	parse := func(body string) bool {
		got, err := parseCardNumbers([]byte(body), "node-a", now.Add(-time.Hour), now, cards)
		if err != nil {
			return false
		}
		return len(got) == 2 && got[0].Index == 0 && got[0].UUID == "GPU-a" && got[1].Index == 1 && got[1].UUID == "GPU-b"
	}
	if !parse(vectorBody(b, a)) {
		t.Fatal("valid out-of-order inventory refused")
	}
	for name, body := range map[string]string{
		"reversed": vectorBody(row("GPU-a", "0000:0a:00.0", "1", "9999"), row("GPU-b", "0001:02:00.0", "0", "9999")),
		"extra":    vectorBody(a, b, row("GPU-c", "0000:01:00.0", "2", "9999")),
		"warning":  `{"warnings":["partial"],` + vectorBody(a, b)[1:],
		"missing":  vectorBody(b), "duplicate": vectorBody(a, b, b),
		"conflict":  vectorBody(b, row("GPU-a", "0000:0a:00.0", "1", "9999")),
		"stale":     vectorBody(b, row("GPU-a", "0000:0a:00.0", "0", "9000")),
		"future":    vectorBody(b, row("GPU-a", "0000:0a:00.0", "0", "10001")),
		"malformed": vectorBody(b, row("GPU-a", "0000:0a:00.0", "0", "NaN")),
		"address":   vectorBody(b, row("GPU-a", "0000:0b:00.0", "0", "9999")),
		"identity":  vectorBody(b, row("GPU-x", "0000:0a:00.0", "0", "9999")),
	} {
		if _, err := parseCardNumbers([]byte(body), "node-a", now.Add(-time.Hour), now, cards); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := parseCardNumbers([]byte(vectorBody(b, a)), "node-a", now, now, cards); err == nil {
		t.Error("accepted evidence predating node creation")
	}
	if _, err := parseCardNumbers([]byte(vectorBody(b, a)), "node-b", now.Add(-time.Hour), now, cards); err == nil {
		t.Error("accepted another node")
	}
	cards["GPU-b"] = cards["GPU-a"]
	if parse(vectorBody(a, row("GPU-b", cards["GPU-b"], "1", "9999"))) {
		t.Error("accepted duplicate PCI address")
	}
}

func TestPrometheusCardNumbers(t *testing.T) {
	const query = `max by (hostname, UUID, pci_bus_id, gpu) (timestamp(DCGM_FI_DEV_GPU_TEMP_CELSIUS{namespace="nvidia-gpu-operator",hostname="node-a"})) or max by (hostname, UUID, pci_bus_id, gpu) (timestamp(DCGM_FI_DEV_GPU_TEMP{namespace="nvidia-gpu-operator",hostname="node-a"})) or max by (hostname, UUID, pci_bus_id, gpu) (timestamp(DCGM_FI_DEV_FB_USED_BYTES{namespace="nvidia-gpu-operator",hostname="node-a"})) or max by (hostname, UUID, pci_bus_id, gpu) (timestamp(DCGM_FI_DEV_FB_USED{namespace="nvidia-gpu-operator",hostname="node-a"}))`
	q := &querier{bodies: map[string]string{query: vectorBody(sample(`{"hostname":"node-a","UUID":"GPU-a","pci_bus_id":"00000000:0A:00.0","gpu":"0"}`, strconv.FormatInt(time.Now().Unix(), 10)))}}
	p, _ := newTestPrometheus(t, q)
	got, err := p.CardNumbers(t.Context(), "node-a", time.Now().Add(-time.Hour), map[string]string{"GPU-a": "0000:0a:00.0"})
	if err != nil || len(got) != 1 || got[0].UUID != "GPU-a" {
		t.Fatal("expected scoped inventory", err)
	}
}

// The captured fixture omits host, PCI and index. Supply those three
// labels explicitly and model the grouping used by the instant query.
func TestCardNumbersRecordedSlices(t *testing.T) {
	rows := evidenceSeries(t, "DCGM_FI_DEV_FB_USED_BYTES", 1)
	if len(rows) != 4 {
		t.Fatal("expected four captured slices")
	}
	ids := map[string]bool{}
	for _, row := range rows {
		var r struct{ Metric map[string]string }
		if err := json.Unmarshal([]byte(row), &r); err != nil {
			t.Fatal(err)
		}
		if r.Metric["GPU_I_ID"] == "" || r.Metric["UUID"] == "" {
			t.Fatal("missing captured slice identity")
		}
		ids[r.Metric["UUID"]] = true
	}
	if len(ids) != 1 {
		t.Fatal("expected one physical card")
	}
	for id := range ids {
		now := time.Unix(10000, 0)
		labels := fmt.Sprintf(`{"hostname":"node-a","UUID":%q,"gpu":"0","pci_bus_id":"00000000:0A:00.0"}`, id)
		row := sample(labels, "9999")
		cards := map[string]string{id: "0000:0a:00.0"}
		if got, err := parseCardNumbers([]byte(vectorBody(row)), "node-a", now.Add(-time.Hour), now, cards); err != nil || len(got) != 1 || got[0].UUID != id {
			t.Fatal("grouped card refused")
		}
		if _, err := parseCardNumbers([]byte(vectorBody(row, row)), "node-a", now.Add(-time.Hour), now, cards); err == nil {
			t.Fatal("duplicate groups accepted")
		}
	}
}

func TestCardNumbersExtraPhysicalCard(t *testing.T) {
	now := time.Unix(10000, 0)
	for _, id := range []string{"GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "unexpected-label"} {
		row := sample(fmt.Sprintf(`{"hostname":"node-a","UUID":%q,"gpu":"0","pci_bus_id":"00000000:0A:00.0"}`, id), "9999")
		_, err := parseCardNumbers([]byte(vectorBody(row)), "node-a", now.Add(-time.Hour), now, map[string]string{})
		if err == nil || strings.Contains(CardNumberReason(err), id) != strings.HasPrefix(id, "GPU-") {
			t.Fatal("extra card must refuse and expose only a validated UUID")
		}
	}
}
