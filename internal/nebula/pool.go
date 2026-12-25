package nebula

// Pool storage: channels (endpoints) and canonical models (models + routes).
//
// The split is deliberate. A channel is a base URL with a key; a canonical
// model is a public name (nebula-<id>) plus the list of channel/model pairs that
// can serve it, each with its own weight. That is what lets kiro-claude-opus-5.5
// and [0.1元]claude-opus-5.5 both answer as claude-opus-5.5 while still letting
// the operator say "the first channel takes 70% of the traffic".
//
// The model list is also the whitelist: only canonical names declared here are
// exposed, so an upstream adding models overnight cannot silently widen the
// catalogue.

import (
	"fmt"
	"strings"
	"time"
)

// Endpoint is one upstream channel: base URL, key and extra headers.
type Endpoint struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	// APIKeys is an optional rotation pool for one channel, e.g. one free
	// account per key. When non-empty it is the effective key set; APIKey
	// mirrors the first entry so older readers still authenticate.
	APIKeys []string          `json:"api_keys,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	// WireProtocol is "chat" (the default when empty) or "responses". Several
	// free gateways have dropped /v1/chat/completions entirely and answer 400
	// chat_completions_disabled, so the protocol is a property of the channel,
	// not of the pool.
	WireProtocol string `json:"wire,omitempty"`
	// RPM is the per-minute call budget. 0 means unlimited.
	RPM int `json:"rpm,omitempty"`
	// MaxConcurrency caps simultaneous calls. 0 means unlimited.
	MaxConcurrency int `json:"max_concurrency,omitempty"`
	// Client is the coding-client identity this channel's traffic pretends to
	// be: "workbuddy" (the default when empty), "codex", "claude", "cursor",
	// "opencode", or "off" to send no identity at all.
	Client string `json:"client,omitempty"`
	// Proxies is an optional per-channel egress pool: when non-empty, traffic
	// for this channel leaves through one of these proxy URLs instead of the
	// global nebula proxy. Each API key is pinned to its own proxy, preferring
	// a distinct exit IP and the lowest measured latency, and fails over to
	// another proxy when the assigned one breaks. Empty keeps the global
	// behaviour.
	Proxies   []string `json:"proxies,omitempty"`
	Enabled   bool     `json:"enabled"`
	CreatedAt int64    `json:"created_at"`
}

// ModelRoute is one channel that can serve a canonical model.
type ModelRoute struct {
	EndpointID string `json:"endpoint_id"`
	// Upstream is the model id that this channel actually expects. It differs
	// from the canonical name whenever the upstream uses its own naming.
	Upstream string `json:"upstream"`
	Weight   int    `json:"weight"`
	Enabled  bool   `json:"enabled"`
}

// Model is a canonical model and its routing table. The canonical name is what
// clients ask for as nebula-<ID>.
type Model struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
	Note    string `json:"note,omitempty"`
	// Weight is this model's chance of being drawn by nebula-allmodel. 0 means
	// the default weight of 1, so an untouched pool draws models evenly.
	Weight    int          `json:"weight,omitempty"`
	Routes    []ModelRoute `json:"routes"`
	CreatedAt int64        `json:"created_at"`
}

func endpointsPath() string { return join(Home(), "endpoints.json") }
func modelsPath() string    { return join(Home(), "models.json") }

// LoadEndpoints returns a copy of the stored channels.
func LoadEndpoints() []Endpoint {
	storeMu.Lock()
	defer storeMu.Unlock()
	return loadEndpointsLocked()
}

func loadEndpointsLocked() []Endpoint {
	raw, err := readFile(endpointsPath())
	if err != nil {
		return nil
	}
	var wrapped struct {
		Endpoints []Endpoint `json:"endpoints"`
	}
	if unmarshal(raw, &wrapped) == nil {
		return normalizeEndpoints(wrapped.Endpoints)
	}
	var bare []Endpoint
	if unmarshal(raw, &bare) == nil {
		return normalizeEndpoints(bare)
	}
	return nil
}

func normalizeEndpoints(list []Endpoint) []Endpoint {
	out := make([]Endpoint, 0, len(list))
	for _, e := range list {
		e.ID = strings.TrimSpace(e.ID)
		e.Name = strings.TrimSpace(e.Name)
		e.BaseURL = strings.TrimRight(strings.TrimSpace(e.BaseURL), "/")
		e.APIKey = strings.TrimSpace(e.APIKey)
		e.APIKeys = normalizeAPIKeys(e.APIKeys)
		if e.APIKey == "" && len(e.APIKeys) > 0 {
			e.APIKey = e.APIKeys[0]
		}
		if e.ID == "" {
			e.ID = newID()
		}
		if e.Name == "" {
			e.Name = hostOf(e.BaseURL)
		}
		e.WireProtocol = normalizeWire(e.WireProtocol)
		e.Client = normalizeClient(e.Client)
		e.Proxies = normalizeProxies(e.Proxies)
		if e.RPM < 0 {
			e.RPM = 0
		}
		if e.MaxConcurrency < 0 {
			e.MaxConcurrency = 0
		}
		if e.CreatedAt == 0 {
			e.CreatedAt = time.Now().Unix()
		}
		out = append(out, e)
	}
	return out
}

func saveEndpointsLocked(list []Endpoint) error {
	return writeJSONAtomic(endpointsPath(), struct {
		Endpoints []Endpoint `json:"endpoints"`
	}{Endpoints: list})
}

// AdoptEndpointClient records the client identity an upstream actually
// accepted, so an automatic correction survives a restart instead of being
// rediscovered with another 403 on the next boot. It is a no-op when the value
// already matches.
func AdoptEndpointClient(id, client string) error {
	storeMu.Lock()
	defer storeMu.Unlock()
	list := loadEndpointsLocked()
	for i := range list {
		if list[i].ID != id {
			continue
		}
		want := normalizeClient(client)
		if normalizeClient(list[i].Client) == want {
			return nil
		}
		list[i].Client = want
		return saveEndpointsLocked(list)
	}
	return nil
}

// UpsertEndpoint adds or edits a channel. An empty API key on an existing entry
// means "unchanged": the panel only ever sees the mask.
func UpsertEndpoint(in Endpoint) (Endpoint, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	list := loadEndpointsLocked()

	in.Name = strings.TrimSpace(in.Name)
	in.BaseURL = strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
	in.APIKey = strings.TrimSpace(in.APIKey)
	in.APIKeys = normalizeAPIKeys(in.APIKeys)
	if in.APIKey == "" && len(in.APIKeys) > 0 {
		in.APIKey = in.APIKeys[0]
	}
	in.WireProtocol = normalizeWire(in.WireProtocol)
	in.Client = normalizeClient(in.Client)
	proxiesOmitted := in.Proxies == nil
	in.Proxies = normalizeProxies(in.Proxies)
	if in.RPM < 0 || in.MaxConcurrency < 0 {
		return Endpoint{}, fmt.Errorf("nebula: rpm and concurrency must be >= 0")
	}
	if in.BaseURL == "" {
		return Endpoint{}, fmt.Errorf("nebula: base_url is required")
	}
	if !strings.HasPrefix(in.BaseURL, "http://") && !strings.HasPrefix(in.BaseURL, "https://") {
		return Endpoint{}, fmt.Errorf("nebula: base_url must start with http:// or https://")
	}
	if in.Name == "" {
		in.Name = hostOf(in.BaseURL)
	}

	in.ID = strings.TrimSpace(in.ID)
	if in.ID == "" {
		in.ID = newID()
		in.CreatedAt = time.Now().Unix()
		list = append(list, in)
		return in, saveEndpointsLocked(list)
	}
	for i := range list {
		if list[i].ID != in.ID {
			continue
		}
		if in.CreatedAt == 0 {
			in.CreatedAt = list[i].CreatedAt
		}
		if in.APIKey == "" && len(in.APIKeys) == 0 {
			in.APIKey = list[i].APIKey
			in.APIKeys = list[i].APIKeys
		}
		// A panel that predates the proxy pool does not send the field at all;
		// preserve the stored proxies instead of wiping the channel's egress.
		if proxiesOmitted && list[i].Proxies != nil {
			in.Proxies = list[i].Proxies
		}
		list[i] = in
		return in, saveEndpointsLocked(list)
	}
	return Endpoint{}, fmt.Errorf("nebula: endpoint %q not found", in.ID)
}

// DeleteEndpoint removes a channel and every route that pointed at it, so a
// model can never advertise a channel that no longer exists.
func DeleteEndpoint(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("nebula: endpoint id is required")
	}
	storeMu.Lock()
	defer storeMu.Unlock()
	list := loadEndpointsLocked()
	kept := make([]Endpoint, 0, len(list))
	for _, e := range list {
		if e.ID != id {
			kept = append(kept, e)
		}
	}
	if err := saveEndpointsLocked(kept); err != nil {
		return err
	}

	models := loadModelsLocked()
	changed := false
	for i := range models {
		routes := models[i].Routes[:0]
		for _, r := range models[i].Routes {
			if r.EndpointID == id {
				changed = true
				continue
			}
			routes = append(routes, r)
		}
		models[i].Routes = routes
	}
	if changed {
		if err := saveModelsLocked(models); err != nil {
			return err
		}
	}
	forgetHealth(id)
	forgetGate(id)
	forgetKeys(id)
	return nil
}

// LoadModels returns a copy of the canonical model table.
func LoadModels() []Model {
	storeMu.Lock()
	defer storeMu.Unlock()
	return loadModelsLocked()
}

func loadModelsLocked() []Model {
	raw, err := readFile(modelsPath())
	if err != nil {
		return nil
	}
	var wrapped struct {
		Models []Model `json:"models"`
	}
	if unmarshal(raw, &wrapped) == nil {
		return normalizeModels(wrapped.Models)
	}
	var bare []Model
	if unmarshal(raw, &bare) == nil {
		return normalizeModels(bare)
	}
	return nil
}

func normalizeModels(list []Model) []Model {
	out := make([]Model, 0, len(list))
	for _, m := range list {
		m.ID = strings.TrimSpace(m.ID)
		if m.ID == "" {
			continue
		}
		if m.CreatedAt == 0 {
			m.CreatedAt = time.Now().Unix()
		}
		if m.Weight < 0 {
			m.Weight = 0
		}
		m.Routes = normalizeRoutes(m.Routes)
		out = append(out, m)
	}
	return out
}

// normalizeWire collapses the protocol field to the two values the router
// speaks. A blank field is chat, which is what every channel written before the
// field existed used.
func normalizeWire(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case WireResponses, "response", "openai-responses":
		return WireResponses
	default:
		return WireChat
	}
}

// normalizeRoutes drops blank entries and collapses duplicates on the same
// (channel, upstream) pair, keeping the first weight.
func normalizeRoutes(list []ModelRoute) []ModelRoute {
	out := make([]ModelRoute, 0, len(list))
	seen := map[string]struct{}{}
	for _, r := range list {
		r.EndpointID = strings.TrimSpace(r.EndpointID)
		r.Upstream = strings.TrimSpace(r.Upstream)
		if r.EndpointID == "" || r.Upstream == "" {
			continue
		}
		key := r.EndpointID + "\x00" + r.Upstream
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if r.Weight < 0 {
			r.Weight = 0
		}
		out = append(out, r)
	}
	return out
}

func saveModelsLocked(list []Model) error {
	return writeJSONAtomic(modelsPath(), struct {
		Models []Model `json:"models"`
	}{Models: list})
}

// UpsertModel adds or edits a canonical model. Its id is also the whitelist
// entry: a model that is not written here is not exposed at all.
func UpsertModel(in Model) (Model, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	list := loadModelsLocked()

	in.ID = cleanCanonical(in.ID)
	if in.ID == "" {
		return Model{}, fmt.Errorf("nebula: model id is required")
	}
	// allmodel is the virtual entry point, not a model: a real model with that
	// id would make the two routes indistinguishable.
	if in.ID == AllModelID {
		return Model{}, fmt.Errorf("nebula: %q is reserved for the all-model entry", AllModelID)
	}
	in.Note = strings.TrimSpace(in.Note)
	in.Routes = normalizeRoutes(in.Routes)

	for i := range list {
		if list[i].ID != in.ID {
			continue
		}
		if in.CreatedAt == 0 {
			in.CreatedAt = list[i].CreatedAt
		}
		list[i] = in
		return in, saveModelsLocked(list)
	}
	in.CreatedAt = time.Now().Unix()
	list = append(list, in)
	return in, saveModelsLocked(list)
}

// DeleteModel removes a canonical model. Unknown ids succeed: the caller asked
// for an absent state and that state already holds.
func DeleteModel(id string) error {
	id = cleanCanonical(id)
	if id == "" {
		return fmt.Errorf("nebula: model id is required")
	}
	storeMu.Lock()
	defer storeMu.Unlock()
	list := loadModelsLocked()
	kept := make([]Model, 0, len(list))
	for _, m := range list {
		if m.ID != id {
			kept = append(kept, m)
		}
	}
	return saveModelsLocked(kept)
}

// cleanCanonical strips the namespace and the surrounding whitespace from a
// model id, so the panel cannot create nebula-nebula-x by pasting a full name.
func cleanCanonical(id string) string {
	s := strings.TrimSpace(id)
	if IsModelName(s) {
		s = PublicName(s)
	}
	return strings.TrimSpace(s)
}

// GroupResult reports what one batch import did. The panel shows these counts
// so "nothing happened" is never ambiguous.
type GroupResult struct {
	Created   []string `json:"created"`
	Merged    []string `json:"merged"`
	Skipped   []string `json:"skipped"`
	Endpoints string   `json:"endpoint_id"`
}

// GroupModels files upstream model ids from one channel into canonical models.
// Overrides wins over the automatic suggestion, which is how an operator says
// "this upstream id answers as that public name" for a one-off.
//
// The batch form is the point: selecting every discovered model of a channel
// and grouping it in one action is what makes adding an upstream a single step
// instead of one form per model.
func GroupModels(endpointID string, upstreams []string, weight int, overrides map[string]string) (GroupResult, error) {
	endpointID = strings.TrimSpace(endpointID)
	if endpointID == "" {
		return GroupResult{}, fmt.Errorf("nebula: endpoint id is required")
	}
	if weight < 0 {
		weight = 0
	}
	if weight == 0 {
		weight = defaultWeight
	}

	storeMu.Lock()
	defer storeMu.Unlock()

	channels := loadEndpointsLocked()
	known := false
	for _, e := range channels {
		if e.ID == endpointID {
			known = true
			break
		}
	}
	if !known {
		return GroupResult{}, fmt.Errorf("nebula: endpoint %q not found", endpointID)
	}

	list := loadModelsLocked()
	byID := make(map[string]int, len(list))
	for i, m := range list {
		byID[m.ID] = i
	}

	res := GroupResult{Endpoints: endpointID}
	for _, raw := range upstreams {
		upstream := strings.TrimSpace(raw)
		if upstream == "" {
			continue
		}
		canonical := cleanCanonical(overrides[upstream])
		if canonical == "" {
			canonical = cleanCanonical(SuggestCanonical(upstream))
		}
		if canonical == "" || canonical == AllModelID {
			res.Skipped = append(res.Skipped, upstream)
			continue
		}
		route := ModelRoute{EndpointID: endpointID, Upstream: upstream, Weight: weight, Enabled: true}
		idx, exists := byID[canonical]
		if !exists {
			list = append(list, Model{
				ID:        canonical,
				Enabled:   true,
				Routes:    []ModelRoute{route},
				CreatedAt: time.Now().Unix(),
			})
			byID[canonical] = len(list) - 1
			res.Created = append(res.Created, canonical)
			continue
		}
		model := list[idx]
		replaced := false
		for i := range model.Routes {
			if model.Routes[i].EndpointID == endpointID && model.Routes[i].Upstream == upstream {
				model.Routes[i].Weight = weight
				model.Routes[i].Enabled = true
				replaced = true
				break
			}
		}
		if !replaced {
			model.Routes = append(model.Routes, route)
		}
		list[idx] = model
		res.Merged = appendUnique(res.Merged, canonical)
	}
	if err := saveModelsLocked(list); err != nil {
		return GroupResult{}, err
	}
	return res, nil
}

// SetModelWeight changes how often nebula-allmodel draws this model. 0 is
// stored as 0 and read as the default weight of 1.
func SetModelWeight(modelID string, weight int) error {
	modelID = cleanCanonical(modelID)
	if modelID == "" || modelID == AllModelID {
		return fmt.Errorf("nebula: model id is required")
	}
	if weight < 0 {
		weight = 0
	}
	storeMu.Lock()
	defer storeMu.Unlock()
	list := loadModelsLocked()
	for i := range list {
		if list[i].ID != modelID {
			continue
		}
		list[i].Weight = weight
		return saveModelsLocked(list)
	}
	return fmt.Errorf("nebula: model %q not found", modelID)
}

// SetRouteWeight changes one route's weight in place. Weight 0 pauses it.
func SetRouteWeight(modelID, endpointID string, weight int) error {
	modelID = cleanCanonical(modelID)
	endpointID = strings.TrimSpace(endpointID)
	if modelID == "" || endpointID == "" {
		return fmt.Errorf("nebula: model id and endpoint id are required")
	}
	if weight < 0 {
		weight = 0
	}
	storeMu.Lock()
	defer storeMu.Unlock()
	list := loadModelsLocked()
	for i := range list {
		if list[i].ID != modelID {
			continue
		}
		for j := range list[i].Routes {
			if list[i].Routes[j].EndpointID == endpointID {
				list[i].Routes[j].Weight = weight
				list[i].Routes[j].Enabled = weight > 0
				return saveModelsLocked(list)
			}
		}
		return fmt.Errorf("nebula: model %q has no route on %q", modelID, endpointID)
	}
	return fmt.Errorf("nebula: model %q not found", modelID)
}

// DeleteRoute removes one channel from one canonical model.
func DeleteRoute(modelID, endpointID string) error {
	modelID = cleanCanonical(modelID)
	endpointID = strings.TrimSpace(endpointID)
	if modelID == "" || endpointID == "" {
		return fmt.Errorf("nebula: model id and endpoint id are required")
	}
	storeMu.Lock()
	defer storeMu.Unlock()
	list := loadModelsLocked()
	for i := range list {
		if list[i].ID != modelID {
			continue
		}
		kept := make([]ModelRoute, 0, len(list[i].Routes))
		for _, r := range list[i].Routes {
			if r.EndpointID != endpointID {
				kept = append(kept, r)
			}
		}
		list[i].Routes = kept
		return saveModelsLocked(list)
	}
	return nil
}
