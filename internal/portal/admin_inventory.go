package portal

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/fwissem/dra-gpu-portal/api/v1alpha1"
	"github.com/fwissem/dra-gpu-portal/internal/auth"
	"github.com/fwissem/dra-gpu-portal/internal/controller"
	"github.com/fwissem/dra-gpu-portal/internal/inventory"
)

// Form fields of "Create pool".
const (
	fieldDriver = "driver"
	fieldModel  = "model"
	// resourceDeviceClasses is the resource the pool creation writes.
	resourceDeviceClasses = "deviceclasses"
)

// safeModel is the form of a product name the portal writes into a
// DeviceClass selector: no quote, backslash or control character, so the
// CEL string literal needs no escaping. A model outside it is listed, and
// its class must be written by hand.
var safeModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._+:()/-]{0,63}$`)

// fragHolder is an assignment that holds a device of a card.
type fragHolder struct {
	Namespace, Name, Device, Memory string
	Consumers                       int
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
}

// fragPool is a pool on the fragmentation page.
type fragPool struct {
	Name, Model, Problem string
	PartlyUsed           int
	Cards                []fragCard
}

// adminFragmentationPage is the data of the fragmentation page.
type adminFragmentationPage struct {
	GeneratedAt string
	Pools       []fragPool
}

func (s *Server) handleAdminFragmentationPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	inv, ok := s.inventoryView(w, r)
	if !ok {
		return
	}
	var list v1alpha1.GPUAssignmentList
	if err := s.kube.List(r.Context(), &list); err != nil {
		s.log.Error("listing the assignments failed", "error", err)
		plain(w, http.StatusServiceUnavailable, "service unavailable")
		return
	}
	page := &adminFragmentationPage{GeneratedAt: inv.GeneratedAt.UTC().Format("2006-01-02 15:04:05 UTC"), Pools: []fragPool{}}
	for _, pv := range inv.Pools {
		fp := fragPool{Name: pv.Name, Model: pv.Model, Problem: pv.Problem, Cards: []fragCard{}}
		for _, c := range pv.Cards {
			fc := fragCard{Card: c, PartlyUsed: c.BusyDevices > 0 && c.FreeDevices > 0, Shapes: c.Sizes, Holders: []fragHolder{}}
			for i := range list.Items {
				a := &list.Items[i]
				if a.Spec.Pool != pv.Name || !holdsDevice(a) || !cardHolds(c, a.Status.ResourcePool, a.Status.Device) {
					continue
				}
				fc.Holders = append(fc.Holders, fragHolder{Namespace: a.Namespace, Name: a.Name, Device: a.Status.Device,
					Memory: a.Spec.Memory.String(), Consumers: len(a.Status.Consumers)})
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
	s.render(w, "admin_fragmentation", data)
}

// cardHolds tells whether the device named by an assignment's status is on
// card c. An assignment without status.resourcePool (reserved before it
// existed) is matched by device name alone, as the inventory counts it.
func cardHolds(c CardView, pool, device string) bool {
	return slices.ContainsFunc(c.members, func(m cardMember) bool {
		return m.name == device && (pool == "" || m.pool == pool)
	})
}

// unpooledModel is a card model the slices list that no pool selects.
type unpooledModel struct {
	Driver, Model string
	// Devices is the number of the model's devices.
	Devices int
	// Classes are the DeviceClasses that are not pools and select the
	// model: one of them could be added to --pools instead.
	Classes []string
	// Proposed is the name proposed for its pool.
	Proposed string
	// CanCreate tells that the portal may create its class; Reason says
	// why not otherwise.
	CanCreate bool
	Reason    string
	// sample is one of the model's devices, to check a class against.
	sample resourcev1.Device
	pool   string
}

// modelKey is a card model of a driver.
type modelKey struct{ driver, model string }

// modelsWithoutPool reads the slices and the DeviceClasses (no cache) and
// returns the card models no configured pool selects, by driver and model.
// A class selects a model when it selects one of its devices, evaluated as
// the inventory does.
func (i *Inventory) modelsWithoutPool(ctx context.Context) ([]unpooledModel, error) {
	var sl resourcev1.ResourceSliceList
	if err := i.reader.List(ctx, &sl); err != nil {
		return nil, fmt.Errorf("list resource slices: %w", err)
	}
	var classes resourcev1.DeviceClassList
	if err := i.reader.List(ctx, &classes); err != nil {
		return nil, fmt.Errorf("list device classes: %w", err)
	}
	models := map[modelKey]*unpooledModel{}
	var order []modelKey
	seen := map[string]bool{}
	for _, s := range sl.Items {
		for _, d := range s.Spec.Devices {
			key := s.Spec.Driver + "\x00" + s.Spec.Pool.Name + "\x00" + d.Name
			if seen[key] {
				continue
			}
			seen[key] = true
			model := stringAttribute(d.Attributes, s.Spec.Driver, i.opts.ProductAttribute)
			k := modelKey{s.Spec.Driver, model}
			m, ok := models[k]
			if !ok {
				m = &unpooledModel{Driver: s.Spec.Driver, Model: model, Classes: []string{}, sample: *d.DeepCopy(), pool: s.Spec.Pool.Name}
				m.sample.ConsumesCounters = nil
				models[k] = m
				order = append(order, k)
			}
			m.Devices++
		}
	}
	var out []unpooledModel
	for _, k := range order {
		m := models[k]
		pooled := false
		for j := range classes.Items {
			c := &classes.Items[j]
			if !selectsSample(ctx, c, m, i.opts) {
				continue
			}
			if slices.Contains(i.pools, c.Name) {
				pooled = true
				break
			}
			m.Classes = append(m.Classes, c.Name)
		}
		if pooled {
			continue
		}
		slices.Sort(m.Classes)
		m.Proposed = proposePoolName(m.Model, m.Driver)
		switch {
		case m.Model == "":
			m.Reason = "Its devices carry no product name (" + i.opts.ProductAttribute + "): a pool selects one product name."
		case len(m.Classes) > 0:
			m.Reason = "A DeviceClass already selects it: add that class to the pools instead of creating another."
		case !safeModel.MatchString(m.Model) || len(validation.IsDNS1123Subdomain(m.Driver)) > 0:
			m.Reason = "Its product name or driver holds characters the portal does not write into a selector: create the DeviceClass by hand."
		default:
			m.CanCreate = true
		}
		out = append(out, *m)
	}
	slices.SortFunc(out, func(a, b unpooledModel) int {
		return strings.Compare(a.Driver+"\x00"+a.Model, b.Driver+"\x00"+b.Model)
	})
	return out, nil
}

// selectsSample tells whether class selects the model's sample device.
func selectsSample(ctx context.Context, class *resourcev1.DeviceClass, m *unpooledModel, opts inventory.Options) bool {
	probe := resourcev1.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "probe"},
		Spec: resourcev1.ResourceSliceSpec{
			Driver: m.Driver, Pool: resourcev1.ResourcePool{Name: m.pool, Generation: 1, ResourceSliceCount: 1},
			Devices: []resourcev1.Device{m.sample},
		},
	}
	p, err := inventory.Build(ctx, class, m.Driver, []resourcev1.ResourceSlice{probe}, nil, inventory.Options{ProductAttribute: opts.ProductAttribute, CardAttribute: opts.CardAttribute})
	return err == nil && len(p.Cards) > 0
}

// stringAttribute is a device's string attribute name, as a slice qualifies
// it: as given, or in the driver's domain when it has none.
func stringAttribute(attrs map[resourcev1.QualifiedName]resourcev1.DeviceAttribute, driver, name string) string {
	if name == "" {
		return ""
	}
	a, ok := attrs[resourcev1.QualifiedName(name)]
	if !ok && !strings.Contains(name, "/") {
		a, ok = attrs[resourcev1.QualifiedName(driver+"/"+name)]
	}
	if !ok || a.StringValue == nil {
		return ""
	}
	return *a.StringValue
}

var nonLabel = regexp.MustCompile(`[^a-z0-9]+`)

// proposePoolName proposes a DeviceClass name for a model of a driver: the
// model as a DNS label, then the driver's name, as in
// "nvidia-a100-sxm4-80gb.gpu.nvidia.com"; the label alone when that is too
// long; "" when the model gives no label.
func proposePoolName(model, driver string) string {
	label := strings.Trim(nonLabel.ReplaceAllString(strings.ToLower(model), "-"), "-")
	if len(label) > validation.DNS1123LabelMaxLength {
		label = strings.TrimRight(label[:validation.DNS1123LabelMaxLength], "-")
	}
	if label == "" {
		return ""
	}
	if name := label + "." + driver; len(validation.IsDNS1123Subdomain(name)) == 0 {
		return name
	}
	return label
}

// poolSelector is the CEL selector of the pool of a model: the driver and
// the product name. The driver is a DNS subdomain and the model matches
// safeModel, so neither needs escaping; the attribute name is a validated
// C identifier, qualified or in the driver's domain. The admission policy
// portal-deviceclass-protection admits exactly this form, with the project
// labels and nothing else in the spec, from the portal's ServiceAccount.
func poolSelector(driver, attribute, model string) string {
	domain, id := driver, attribute
	if d, a, ok := strings.Cut(attribute, "/"); ok {
		domain, id = d, a
	}
	return fmt.Sprintf(`device.driver == "%s" && device.attributes["%s"].%s == "%s"`, driver, domain, id, model)
}

// adminPoolsPage is the data of the pools page.
type adminPoolsPage struct {
	Pools  []string
	Models []unpooledModel
}

func (s *Server) handleAdminPoolsPage(w http.ResponseWriter, r *http.Request) {
	id, _ := auth.FromContext(r.Context())
	models, err := s.inventory.modelsWithoutPool(r.Context())
	if err != nil {
		s.log.Error("reading the card models failed", "error", err)
		plain(w, http.StatusServiceUnavailable, "service unavailable")
		return
	}
	data, ok := s.adminPage(w, r, id, "pools")
	if !ok {
		return
	}
	data.AdminP = &adminPoolsPage{Pools: s.cfg.Pools, Models: append([]unpooledModel{}, models...)}
	s.render(w, "admin_pools", data)
}

func (s *Server) handleAdminPoolCreate(w http.ResponseWriter, r *http.Request, id auth.Identity, _ FreshChecker) {
	if !s.allowWrite(w, r, id) {
		return
	}
	ctx := r.Context()
	f := assignmentFlow{back: routeAdminPools, backText: "Back to the pools", active: "admin", admin: true}
	driver, model := r.PostFormValue(fieldDriver), r.PostFormValue(fieldModel)
	models, err := s.inventory.modelsWithoutPool(ctx)
	if err != nil {
		s.log.Error("reading the card models failed", "error", err)
		plain(w, http.StatusServiceUnavailable, "service unavailable")
		return
	}
	i := slices.IndexFunc(models, func(m unpooledModel) bool { return m.Driver == driver && m.Model == model })
	if i < 0 {
		s.writeRefusedIn(w, id, f, http.StatusConflict, "Pool refused", "That card model is not one without a pool (any more); open the page again.")
		return
	}
	m := &models[i]
	if !m.CanCreate {
		s.writeRefusedIn(w, id, f, http.StatusUnprocessableEntity, "Pool refused", m.Reason)
		return
	}
	name := strings.TrimSpace(r.PostFormValue(fieldName))
	if name == "" {
		name = m.Proposed
	}
	if bad := validation.IsDNS1123Subdomain(name); len(bad) > 0 || name == "" {
		s.writeRefusedIn(w, id, f, http.StatusUnprocessableEntity, "Pool refused",
			"The name must be a DNS subdomain: lower-case letters, digits, '-' and '.', at most 253 characters, starting and ending with a letter or digit.")
		return
	}
	class := &resourcev1.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
			controller.LabelPartOf: controller.PartOfValue, LabelManagedBy: ManagedByValue,
		}},
		Spec: resourcev1.DeviceClassSpec{Selectors: []resourcev1.DeviceSelector{
			{CEL: &resourcev1.CELDeviceSelector{Expression: poolSelector(m.Driver, s.cfg.ProductAttribute, m.Model)}},
		}},
	}
	// The class must select the model it is made for, as the inventory
	// evaluates selectors.
	if !selectsSample(ctx, class, m, s.inventory.opts) {
		s.log.Error("the proposed pool class does not select its model", "driver", m.Driver, "model", m.Model)
		plain(w, http.StatusInternalServerError, "internal error")
		return
	}
	if err := s.kube.Create(ctx, class); err != nil {
		if apierrors.IsAlreadyExists(err) {
			s.writeRefusedIn(w, id, f, http.StatusConflict, "Pool refused", "A DeviceClass named "+name+" already exists; choose another name.")
			return
		}
		if code, msg, ok := apiRefusal(err); ok {
			s.writeRefusedIn(w, id, f, code, "Pool refused", msg)
			return
		}
		s.log.Error("creating a device class failed", "user", id.User, "name", name, "error", err)
		plain(w, http.StatusBadGateway, "the device class could not be created")
		return
	}
	// A cluster-scoped object: no event (it would land in the default
	// namespace); the log line is the record.
	s.adminAudit(ctx, id, verbCreate, resourceDeviceClasses, "", name, nil, "", "")
	data := pageData{User: id.User, Admin: true, Active: "admin", Message: &messagePage{
		Title: "DeviceClass " + name + " created",
		Text: "It selects the cards of model " + m.Model + " of driver " + m.Driver + ". It is not a pool yet: the pools are an allowlist set at install. " +
			"Add it to the pools of your overlay, which sets them together: the controller's and the portal's --pools below, and the pools of the admission policies and of their parameters. " +
			"Until then the write protection does not cover the class, so users who may create ResourceClaims can claim these devices through it directly; delete the class if the overlay is not changed soon.",
		Code:     "--pools=" + strings.Join(append(slices.Clone(s.cfg.Pools), name), ","),
		Back:     routeAdminPools,
		BackText: "Back to the pools",
		Done:     true,
	}}
	s.renderStatus(w, http.StatusCreated, "message", data)
}
