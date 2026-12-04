package portal

import (
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/fwissem/opengpuaas/api/v1alpha1"
	"github.com/fwissem/opengpuaas/internal/auth"
)

// fragHolder is an assignment that holds a device of a card.
type fragHolder struct {
	Namespace, Name, Device, Memory string
	// ReadableDevice names the device as the inventory does, the raw
	// Device when it cannot.
	ReadableDevice string
	Consumers      int
}

// fragCard is a card on the fragmentation page.
type fragCard struct {
	Card CardView
	// PartlyUsed tells that the card holds devices in use and has free
	// devices: its holders keep it from being whole.
	PartlyUsed bool
	// Shapes are the remaining shapes: the sizes and their free devices.
	Shapes  []SizeView
	Holders []fragHolder
	// Bar is the card's slice bar, naming the holders.
	Bar *cardBar
}

// fragPool is a pool on the fragmentation page.
type fragPool struct {
	Name, Title, Model, Problem string
	PartlyUsed                  int
	Cards                       []fragCard
}

// adminFragmentationPage is the data of the fragmentation page.
type adminFragmentationPage struct {
	GeneratedAt time.Time
	Pools       []fragPool
}

func (s *Server) handleAdminFragmentationPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	inv, ok := s.inventoryView(w, r)
	if !ok {
		return
	}
	var list v1alpha1.GPUReservationList
	if err := s.kube.List(r.Context(), &list); err != nil {
		s.log.Error("listing the assignments failed", "error", err)
		s.refuseUnavailable(w, r)
		return
	}
	page := &adminFragmentationPage{GeneratedAt: inv.GeneratedAt, Pools: []fragPool{}}
	classes := segClasses(list.Items)
	for _, pv := range inv.Pools {
		fp := fragPool{Name: pv.Name, Title: pv.ReadableName, Model: pv.Model, Problem: pv.Problem, Cards: []fragCard{}}
		cp, _ := inv.catalog.Pool(pv.Name)
		for _, c := range pv.Cards {
			segs := colour(sliceBar(c.card, pv.migMode, holderWords(pv.Name, c.Attribute, list.Items)), classes)
			fc := fragCard{Card: c, PartlyUsed: c.BusyDevices > 0 && c.FreeDevices > 0, Shapes: c.Sizes, Holders: []fragHolder{},
				Bar: newCardBar(c.Number, c.card, pv.migMode, segs)}
			for i := range list.Items {
				a := &list.Items[i]
				onCard := func(d string) bool { return cardHolds(c, a.Status.ResourcePool, d) }
				if a.Spec.Pool != pv.Name || !holdsDevice(a) || !(onCard(a.Status.Device) || slices.ContainsFunc(a.Status.Devices, onCard)) {
					continue
				}
				// A reservation of whole cards holds this card whole.
				size := a.Spec.SliceSize()
				if _, whole := a.Spec.WholeCards(); whole {
					size = c.card.FullSize
				}
				readable := cp.DeviceLabel(c.card, size)
				fc.Holders = append(fc.Holders, fragHolder{Namespace: a.Namespace, Name: a.Name, Device: a.Status.Device,
					ReadableDevice: readable, Memory: size.String(), Consumers: len(a.Status.Consumers)})
			}
			slices.SortFunc(fc.Holders, func(a, b fragHolder) int {
				return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
			})
			if fc.PartlyUsed {
				fp.PartlyUsed++
			}
			fp.Cards = append(fp.Cards, fc)
		}
		page.Pools = append(page.Pools, fp)
	}
	data, ok := s.adminPage(w, r, id, "fragmentation")
	if !ok {
		return
	}
	data.AdminF = page
	s.render(w, r, "admin_fragmentation", data)
}

// cardHolds tells whether the device named by an assignment's status is on
// card c. An assignment without status.resourcePool (reserved before it
// existed) is matched by device name alone, as the inventory counts it.
func cardHolds(c CardView, pool, device string) bool {
	return slices.ContainsFunc(c.members, func(m cardMember) bool {
		return m.name == device && (pool == "" || m.pool == pool)
	})
}
