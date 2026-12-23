package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fwissem/opengpuaas/internal/miglayout"
	"k8s.io/apimachinery/pkg/util/validation"
)

// CardNumbers cross-checks the driver's full physical inventory against one
// instant DCGM scrape. It is for a read-only estimate, never permission to
// write a layout. timestamp() returns scrape time, not query evaluation time.
func (p *Prometheus) CardNumbers(ctx context.Context, node string, created time.Time, cards map[string]string) ([]miglayout.CardNumber, error) {
	if len(validation.IsDNS1123Subdomain(node)) != 0 || len(cards) == 0 || created.IsZero() {
		return nil, errors.New("node inventory is incomplete")
	}
	raw, err := os.ReadFile(p.tokenFile)
	if err != nil || len(strings.TrimSpace(string(raw))) == 0 {
		return nil, errors.New("monitoring identity unavailable")
	}
	q := fmt.Sprintf("timestamp(DCGM_FI_SYSTEM_DRIVER_VERSION{namespace=%q,hostname=%q})", p.namespace, node)
	body, err := p.queryBody(ctx, strings.TrimSpace(string(raw)), q, time.Now())
	if err != nil {
		return nil, errors.New("card inventory query failed")
	}
	return parseCardNumbers(body, node, created, time.Now(), cards)
}

// DCGM prints eight domain digits, while DRA may use four. With fixed
// widths, domain, bus, device and function compare in PCI numeric order.
var pciAddress = regexp.MustCompile(`^(?:0000)?([0-9a-f]{4}:[0-9a-f]{2}:[01][0-9a-f]\.[0-7])$`)

func parseCardNumbers(body []byte, node string, created, now time.Time, cards map[string]string) ([]miglayout.CardNumber, error) {
	var v vector
	if json.Unmarshal(body, &v) != nil || v.Status != "success" || v.Error != "" || len(v.Warnings) != 0 || v.Data.ResultType != "vector" || len(cards) == 0 || len(v.Data.Result) != len(cards) {
		return nil, errors.New("monitoring did not return a complete card list")
	}
	result := make([]miglayout.CardNumber, len(cards))
	seen := make(map[string]bool, len(cards))
	buses := make([]string, len(cards))
	for _, r := range v.Data.Result {
		var stamp string
		if len(r.Value) != 2 || json.Unmarshal(r.Value[1], &stamp) != nil {
			return nil, errors.New("missing card timestamp")
		}
		ts, err := strconv.ParseFloat(stamp, 64)
		if err != nil || !finite(ts) || ts < 0 || ts > float64(now.UnixMilli())/1000 || ts < float64(now.Add(-2*ScrapeSlack).UnixMilli())/1000 || ts < float64(created.UnixMilli())/1000 {
			return nil, errors.New("card observation is stale or outside the node lifetime")
		}
		uuid := r.Metric[labelUUID]
		index, err := strconv.Atoi(r.Metric["gpu"])
		if err != nil || index < 0 || index >= len(result) || strconv.Itoa(index) != r.Metric["gpu"] || result[index].UUID != "" || uuid == "" || seen[uuid] || r.Metric["hostname"] != node {
			return nil, errors.New("card identities or indices are inconsistent")
		}
		addr := pciAddress.FindStringSubmatch(strings.ToLower(r.Metric["pci_bus_id"]))
		driver := pciAddress.FindStringSubmatch(strings.ToLower(cards[uuid]))
		if addr == nil || driver == nil || addr[1] != driver[1] {
			return nil, errors.New("card PCI address disagrees with the driver")
		}
		seen[uuid] = true
		buses[index] = addr[1]
		result[index] = miglayout.CardNumber{Index: index, UUID: uuid}
	}
	// Every index must equal the rank of that card in strict PCI order.
	for i := 1; i < len(buses); i++ {
		if buses[i-1] >= buses[i] {
			return nil, errors.New("card indices disagree with PCI ordering")
		}
	}
	return result, nil
}
