// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/JamesonRGrieve/tofu-opnsense/internal/opnsense"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                 = (*objectResource)(nil)
	_ resource.ResourceWithConfigure    = (*objectResource)(nil)
	_ resource.ResourceWithImportState  = (*objectResource)(nil)
	_ resource.ResourceWithUpgradeState = (*objectResource)(nil)
)

// schemaVersion is bumped whenever the persisted shape changes. v1 moved `body`
// from a monolithic JSON string to a per-key map(string) (each value the JSON
// encoding of that field) so the plan diffs per managed key and unmanaged
// upstream keys never render `→ null`. See UpgradeState.
const schemaVersion = 1

// NewObjectResource constructs the generic opnsense_object resource.
func NewObjectResource() resource.Resource { return &objectResource{} }

type objectResource struct {
	client *opnsense.Client
}

// objectModel is the state/plan shape for opnsense_object. `Body` is a per-key
// map: each value is the compact JSON encoding of that field's value (scalar,
// array, or object), so the plan diffs one managed key at a time and unmanaged
// device keys never render `→ null`.
type objectModel struct {
	ID          types.String `tfsdk:"id"`
	Module      types.String `tfsdk:"module"`
	Controller  types.String `tfsdk:"controller"`
	UUID        types.String `tfsdk:"uuid"`
	Singleton   types.Bool   `tfsdk:"singleton"`
	Reconfigure types.String `tfsdk:"reconfigure"`
	ItemSuffix  types.String `tfsdk:"item_suffix"`
	SetCommand  types.String `tfsdk:"set_command"`
	Envelope    types.String `tfsdk:"envelope"`
	Body        types.Map    `tfsdk:"body"`
	MatchKeys   types.List   `tfsdk:"match_keys"`
}

// bareSuffix is the sentinel item_suffix value selecting the empty/bare verb
// family (add/get/set/del with no noun). A handful of controllers — os-acme
// (add/get/update/del) and core IPsec VTI (add/get/set/del) — name their verbs
// with no noun at all, which the default-to-"Item" rule cannot express.
const bareSuffix = "none"

// itemSuffix is the collection-item command noun (default "Item"), so the verbs
// become add<Suffix>/get<Suffix>/set<Suffix>/del<Suffix>. The base model uses
// "Item"; OPNsense plugins like os-haproxy (addServer/getServer/…) and
// os-acme-client (addCertificate/…) use a bespoke noun instead. The sentinel
// "none" selects bare verbs (add/get/set/del).
func itemSuffix(m objectModel) string {
	s := m.ItemSuffix.ValueString()
	switch s {
	case "":
		return "Item"
	case bareSuffix:
		return ""
	default:
		return s
	}
}

// setVerb is the update command. It is `set<suffix>` by default, but a few
// controllers diverge — os-acme uses `update` (no suffix) where the rest use
// `set`. `set_command`, when set, overrides the whole verb verbatim.
func setVerb(m objectModel) string {
	if v := m.SetCommand.ValueString(); v != "" {
		return v
	}
	return "set" + itemSuffix(m)
}

// envelopeKey is the JSON wrap/unwrap key. For the base model it equals the
// controller (`{"alias":{…}}`); plugin items envelope under the item noun, not
// the controller (os-haproxy `addServer` under `haproxy/settings` expects
// `{"server":{…}}`), so `envelope` overrides it when set.
func envelopeKey(m objectModel) string {
	if e := m.Envelope.ValueString(); e != "" {
		return e
	}
	return m.Controller.ValueString()
}

func (r *objectResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_object"
}

func (r *objectResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: schemaVersion,
		MarkdownDescription: "A generic OPNsense API resource addressed by `module`/`controller`. " +
			"Covers the standard model CRUD pattern (`addItem`/`getItem`/`setItem`/`delItem` plus a " +
			"`reconfigure`/apply call) for collection items such as `firewall`/`alias`, `firewall`/`filter` (rule), " +
			"`unbound`/`host_override`; and the settings-singleton `get`/`set` pattern (`singleton = true`) for " +
			"controllers like `unbound`/`general` or `firewall`/`settings`. " +
			"`body` declares only the keys this resource manages; device-returned keys outside `body` are ignored " +
			"for drift, so a subset declaration imports to 0-diff and never clobbers unmanaged fields.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Resource id — `<module>/<controller>` for a singleton, `<module>/<controller>/<uuid>` for a collection item.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"module": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "API module, e.g. `firewall`, `unbound`, `interfaces`. First path segment under `/api`.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"controller": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "API controller, e.g. `alias`, `filter`, `host_override`, `general`. " +
					"Also the JSON envelope key used to wrap `body` on write and to unwrap the device object on read.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"uuid": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Server-assigned UUID of a collection item (empty for a `singleton`). " +
					"Captured from the `addItem` response on create.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"singleton": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				MarkdownDescription: "When true this is a settings singleton: create/update via `<module>/<controller>/set` and " +
					"read via `<module>/<controller>/get` (no UUID); destroy is a no-op. When false (default) it is a collection " +
					"item driven by `addItem`/`getItem/<uuid>`/`setItem/<uuid>`/`delItem/<uuid>`.",
				PlanModifiers: []planmodifier.Bool{requiresReplaceBool{}},
			},
			"reconfigure": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Command path (relative to `/api`) to POST after every write to apply the change, " +
					"e.g. `firewall/alias/reconfigure` or `unbound/service/reconfigure`. Omit to skip the apply step.",
			},
			"item_suffix": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Collection-item command noun (default `Item`). The CRUD verbs become " +
					"`add<suffix>`/`get<suffix>`/`set<suffix>`/`del<suffix>`. OPNsense plugins use bespoke nouns " +
					"instead of the base-model `Item`: os-haproxy → `Server`/`Backend`/`Frontend`/`Acl`/`Action`. " +
					"The sentinel `none` selects bare verbs (`add`/`get`/`set`/`del`, no noun) for controllers like " +
					"os-acme and core IPsec VTI. Ignored for `singleton`.",
			},
			"set_command": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Override for the update verb (default `set<suffix>`). os-acme uses `update` " +
					"where the rest of OPNsense uses `set`; set `set_command = \"update\"` for those controllers.",
			},
			"envelope": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "JSON wrap/unwrap key for `body` (default: `controller`). The base model envelopes " +
					"under the controller (`{\"alias\":{…}}`); plugin items envelope under the item noun, not the " +
					"controller — os-haproxy `addServer` (controller `settings`) expects `{\"server\":{…}}`, so set " +
					"`envelope = \"server\"`.",
			},
			"body": schema.MapNestedAttribute{
				Optional: true,
				Computed: true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"json": schema.StringAttribute{
							Required:            true,
							MarkdownDescription: "The JSON encoding of this field's value — a scalar (`\"web\"`, `1`, `true`), an array, or an object.",
						},
					},
				},
				MarkdownDescription: "The declared (managed) fields, one map entry per top-level key, each a " +
					"`{ json = <jsonencode(value)> }` object — author it as " +
					"`{ for k, v in {…} : k => { json = jsonencode(v) } }`. Modeling it as a map of nested objects " +
					"(NOT a `map(string)`) is deliberate: Terraform validates a nested-object map PER ELEMENT, so the " +
					"subset plan modifier can legally keep each unmanaged/subset-matched key at its prior value (never " +
					"`→ null`) while taking only the genuinely-changed managed keys from config — one key at a time, with " +
					"comma-list multi-value fields compared as unordered sets. State holds the object projected down to the " +
					"managed keys (OptionField-collapsed, comma-normalized); a `map(string)` body would instead be " +
					"validated whole-value and reject the per-key merge. A declared subset that matches the live object " +
					"imports/re-plans to 0-diff; a changed key surfaces alone; the wire write sends only the changed keys.",
				PlanModifiers: []planmodifier.Map{subsetSuppressMap{}},
			},
			"match_keys": schema.ListAttribute{
				Optional:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Body keys that uniquely identify an existing collection item for ADOPTION. When set, " +
					"create first searches (`search<suffix>`) for an item whose every match_key value equals the declared " +
					"`body` value; a unique hit is ADOPTED (its uuid captured, no duplicate `addItem`), so a `for_each` that " +
					"newly covers an item already present on the device imports to 0-diff instead of creating a duplicate. No " +
					"match falls back to `addItem`; multiple matches is an error. Ignored for `singleton`. Requires the " +
					"controller to support `search<suffix>` (the standard MVC grid search). Example: a VLAN uses " +
					"`match_keys = [\"tag\", \"if\"]` so it adopts the live VLAN with that tag on that parent.",
			},
		},
	}
}

func (r *objectResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	client, ok := req.ProviderData.(*opnsense.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data",
			fmt.Sprintf("expected *opnsense.Client, got %T", req.ProviderData))
		return
	}
	r.client = client
}

// cmdPath builds an /api command path: /<module>/<controller>/<command>[/<uuid>].
func cmdPath(module, controller, command, uuid string) string {
	p := "/" + strings.Trim(module, "/") + "/" + strings.Trim(controller, "/") + "/" + command
	if uuid != "" {
		p += "/" + uuid
	}
	return p
}

// wrap envelopes the declared body under the controller key, as OPNsense
// addItem/setItem/set expect: {"<controller>": {...body}}.
func wrap(controller string, body []byte) ([]byte, error) {
	if controller == "alias" {
		body = aliasContentToNewlines(body)
	}
	var inner json.RawMessage = body
	return json.Marshal(map[string]json.RawMessage{controller: inner})
}

// aliasContentToNewlines rewrites a firewall alias `content` field from the
// comma-joined form (how the declared body and the read-back OptionField are
// normalized, so the subset merge reaches 0-diff) to OPNsense's on-write form:
// newline-separated entries. setItem validates the whole `content` string as a
// single host/network otherwise ("…,… is not a valid hostname"). Read stays
// comma (collapseOptionFields), so the round-trip remains 0-diff. No-op when
// content is absent or contains no comma.
func aliasContentToNewlines(body []byte) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	raw, ok := m["content"]
	if !ok {
		return body
	}
	var content string
	if json.Unmarshal(raw, &content) != nil || !strings.Contains(content, ",") {
		return body
	}
	nl, err := json.Marshal(strings.ReplaceAll(content, ",", "\n"))
	if err != nil {
		return body
	}
	m["content"] = nl
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// unwrap extracts the {"<controller>": {...}} envelope returned by
// getItem/get. Returns (object, true) on success, ("", false) when the
// envelope is absent or the node is empty/missing (item gone).
func unwrap(controller string, raw []byte) (string, bool) {
	var env map[string]json.RawMessage
	if json.Unmarshal(raw, &env) != nil {
		return "", false
	}
	node, ok := env[controller]
	if !ok {
		return "", false
	}
	// getBase returns [] (empty object) for a missing UUID; treat an empty
	// object as "not found" so a deleted item is removed from state.
	var obj map[string]json.RawMessage
	if json.Unmarshal(node, &obj) != nil || len(obj) == 0 {
		return "", false
	}
	compact, err := compactJSON(node)
	if err != nil {
		return "", false
	}
	return compact, true
}

// apiResult is the common OPNsense write-command response envelope.
type apiResult struct {
	Result      string                     `json:"result"`
	UUID        string                     `json:"uuid"`
	Validations map[string]json.RawMessage `json:"validations"`
}

// checkResult parses a write-command response and returns an error when the
// API reports a failure or validation errors. uuid is the captured item id.
func checkResult(op string, raw []byte) (string, error) {
	var res apiResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("opnsense %s: invalid JSON response: %s", op, string(raw))
	}
	switch res.Result {
	case "saved", "deleted", "ok":
		return res.UUID, nil
	case "":
		// Some action commands (reconfigure) return {"status":"ok"} with no
		// "result" key — accept an absent result as success.
		return res.UUID, nil
	default:
		if len(res.Validations) > 0 {
			vs, _ := json.Marshal(res.Validations)
			return "", fmt.Errorf("opnsense %s failed: %s (validations: %s)", op, res.Result, string(vs))
		}
		return "", fmt.Errorf("opnsense %s failed: result=%q (%s)", op, res.Result, string(raw))
	}
}

// reconfigure POSTs the configured apply command, if any.
func (r *objectResource) reconfigure(m objectModel) error {
	if m.Reconfigure.IsNull() || m.Reconfigure.ValueString() == "" {
		return nil
	}
	p := "/" + strings.Trim(m.Reconfigure.ValueString(), "/")
	if _, err := r.client.Post(p, nil); err != nil {
		return fmt.Errorf("reconfigure %s: %w", p, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// body <-> JSON bridge. `body` is a map(string): one entry per managed top-level
// key, each value the compact JSON encoding of that field's value. Read stores
// the FULL live object as a map (collapsed OptionFields normalized first), so the
// plan diffs per key and the subset plan modifier keeps unmanaged keys at prior —
// they never render →null or reach the wire.
// ---------------------------------------------------------------------------

// bodyElem is the nested object each body map entry holds: the JSON encoding of
// that field's value. A map of these (vs a map(string)) is what makes the body a
// NestedType, which Terraform validates PER ELEMENT — the property that lets the
// plan modifier legally keep some keys at prior while taking others from config.
type bodyElem struct {
	JSON types.String `tfsdk:"json"`
}

// bodyElemType is the attr.Type of a bodyElem, needed to build a types.Map value.
var bodyElemType = types.ObjectType{AttrTypes: map[string]attr.Type{"json": types.StringType}}

// bodyMap decodes the nested-object body value into a Go map of JSON fragments,
// extracting each element's `.json` string.
func bodyMap(ctx context.Context, v types.Map) (map[string]string, diag.Diagnostics) {
	var diags diag.Diagnostics
	out := map[string]string{}
	if v.IsNull() || v.IsUnknown() {
		return out, diags
	}
	elems := map[string]bodyElem{}
	diags.Append(v.ElementsAs(ctx, &elems, false)...)
	for k, e := range elems {
		out[k] = e.JSON.ValueString()
	}
	return out, diags
}

// bodyToJSON reconstructs the upstream JSON object from the body map, splicing
// each value in verbatim as a JSON fragment so types round-trip exactly. Errors
// if any value is not valid JSON.
func bodyToJSON(bm map[string]string) ([]byte, error) {
	obj := make(map[string]json.RawMessage, len(bm))
	for k, v := range bm {
		if !json.Valid([]byte(v)) {
			return nil, fmt.Errorf("body[%q] is not valid JSON: %s", k, v)
		}
		obj[k] = json.RawMessage(v)
	}
	return json.Marshal(obj)
}

// objectToBody converts a full upstream JSON object to a body map: every
// top-level key -> compact JSON encoding of its value.
func objectToBody(full []byte) (map[string]string, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(full, &obj); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(obj))
	for k, raw := range obj {
		c, err := compactJSON(raw)
		if err != nil {
			return nil, err
		}
		out[k] = c
	}
	return out, nil
}

// tfBody wraps a Go body map as a nested-object types.Map value (each value a
// `{ json = <fragment> }` object).
func tfBody(ctx context.Context, bm map[string]string) (types.Map, diag.Diagnostics) {
	elems := make(map[string]bodyElem, len(bm))
	for k, v := range bm {
		elems[k] = bodyElem{JSON: types.StringValue(v)}
	}
	return types.MapValueFrom(ctx, bodyElemType, elems)
}

func (r *objectResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m objectModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	bm, d := bodyMap(ctx, m.Body)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	body, jerr := bodyToJSON(bm)
	if jerr != nil {
		resp.Diagnostics.AddError("Invalid body", jerr.Error())
		return
	}
	module, controller := m.Module.ValueString(), m.Controller.ValueString()
	payload, err := wrap(envelopeKey(m), body)
	if err != nil {
		resp.Diagnostics.AddError("OPNsense create: failed to build payload", err.Error())
		return
	}

	if m.Singleton.ValueBool() {
		raw, err := r.client.Post(cmdPath(module, controller, "set", ""), payload)
		if err != nil {
			resp.Diagnostics.AddError("OPNsense create failed", err.Error())
			return
		}
		if _, err := checkResult("set", raw); err != nil {
			resp.Diagnostics.AddError("OPNsense create failed", err.Error())
			return
		}
		m.UUID = types.StringValue("")
		m.ID = types.StringValue(module + "/" + controller)
	} else {
		// Adopt an existing item when match_keys identifies one — import-to-0-diff
		// instead of POSTing a duplicate. A for_each that newly covers a live
		// device object (e.g. a VLAN present on the box but never in state) adopts
		// it rather than creating a second copy.
		adopted, existingUUID, aerr := r.adoptExisting(ctx, m, body)
		if aerr != nil {
			resp.Diagnostics.AddError("OPNsense adopt-on-create failed", aerr.Error())
			return
		}
		if adopted {
			m.UUID = types.StringValue(existingUUID)
			m.ID = types.StringValue(module + "/" + controller + "/" + existingUUID)
			// Pure adoption: the item already exists with its current config, so no
			// addItem and no reconfigure. The declared body is stored verbatim and
			// the next Read reconciles it against the device, so any genuine intent
			// drift surfaces as a normal update on the following plan.
			resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
			return
		}
		addCmd := "add" + itemSuffix(m)
		raw, err := r.client.Post(cmdPath(module, controller, addCmd, ""), payload)
		if err != nil {
			resp.Diagnostics.AddError("OPNsense create failed", err.Error())
			return
		}
		uuid, err := checkResult(addCmd, raw)
		if err != nil {
			resp.Diagnostics.AddError("OPNsense create failed", err.Error())
			return
		}
		if uuid == "" {
			resp.Diagnostics.AddError("OPNsense create failed", addCmd+" returned no uuid: "+string(raw))
			return
		}
		m.UUID = types.StringValue(uuid)
		m.ID = types.StringValue(module + "/" + controller + "/" + uuid)
	}

	if err := r.reconfigure(m); err != nil {
		resp.Diagnostics.AddError("OPNsense reconfigure failed", err.Error())
		return
	}
	// Store the declared body verbatim so create plan/state are consistent;
	// the next refresh (Read) replaces it with the full device object.
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// adoptExisting searches for an existing collection item whose declared
// match_keys all equal the planned body's values and, if a unique one is found,
// returns its uuid so Create adopts it instead of POSTing a duplicate addItem.
// This makes a for_each expansion over already-present device objects (e.g. VLANs
// that exist live but were never in state) import-to-0-diff. Returns
// (false, "", nil) when match_keys is empty or no row matches → the caller falls
// back to addItem. Multiple matches is an ambiguous-adoption error.
func (r *objectResource) adoptExisting(ctx context.Context, m objectModel, body []byte) (bool, string, error) {
	var keys []string
	if !m.MatchKeys.IsNull() && !m.MatchKeys.IsUnknown() {
		if diags := m.MatchKeys.ElementsAs(ctx, &keys, false); diags.HasError() {
			return false, "", fmt.Errorf("invalid match_keys")
		}
	}
	if len(keys) == 0 {
		return false, "", nil
	}
	var decl map[string]json.RawMessage
	if err := json.Unmarshal(body, &decl); err != nil {
		return false, "", fmt.Errorf("body is not a JSON object: %w", err)
	}
	for _, k := range keys {
		if _, ok := decl[k]; !ok {
			return false, "", fmt.Errorf("match_keys references %q, which is absent from body", k)
		}
	}
	searchCmd := "search" + itemSuffix(m)
	// rowCount -1 / a large page returns the full grid; default search paginates.
	raw, err := r.client.Post(
		cmdPath(m.Module.ValueString(), m.Controller.ValueString(), searchCmd, ""),
		[]byte(`{"current":1,"rowCount":-1}`))
	if err != nil {
		return false, "", fmt.Errorf("%s: %w", searchCmd, err)
	}
	var sr struct {
		Rows []map[string]json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal(raw, &sr); err != nil {
		return false, "", fmt.Errorf("%s: invalid search response: %s", searchCmd, string(raw))
	}
	matched := matchUUIDs(sr.Rows, decl, keys)
	switch len(matched) {
	case 0:
		return false, "", nil
	case 1:
		return true, matched[0], nil
	default:
		return false, "", fmt.Errorf("%s/%s: %d existing items match match_keys %v — ambiguous adoption",
			m.Module.ValueString(), m.Controller.ValueString(), len(matched), keys)
	}
}

// matchUUIDs returns the uuids of the search rows whose every match key equals
// the declared body value (compared as scalars via rawToString). Pure, so the
// adoption-matching rule is unit-testable independent of the HTTP transport.
func matchUUIDs(rows []map[string]json.RawMessage, decl map[string]json.RawMessage, keys []string) []string {
	var matched []string
	for _, row := range rows {
		ok := true
		for _, k := range keys {
			if rawToString(row[k]) != rawToString(decl[k]) {
				ok = false
				break
			}
		}
		if ok {
			if uuid := rawToString(row["uuid"]); uuid != "" {
				matched = append(matched, uuid)
			}
		}
	}
	return matched
}

// rawToString reduces a raw JSON value to a comparable scalar string: a JSON
// string yields its contents, anything else (number/bool) its compact literal.
// This lets match_keys compare a search row's value to the declared body value
// without caring whether the API rendered a tag as "58" or 58.
func rawToString(r json.RawMessage) string {
	if len(r) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(r, &s) == nil {
		return s
	}
	return strings.TrimSpace(string(r))
}

// collapseOptionFields rewrites OPNsense OptionField objects in a read-back body
// down to the plain value a config body declares. OPNsense returns a select field
// as a map of every option to {value,selected}, e.g.
//
//	{"inet":{"value":"IPv4","selected":1},"inet6":{"value":"IPv6","selected":0}}
//
// while the declared body sends just "inet". Without collapsing, the stored state
// never structurally matches the declared subset, so the per-key subset merge
// fails and the item is re-written on every apply (harmless for most, fatal where the field is
// required on write). This normalizes the read object so a subset declaration
// reaches a true 0-diff. Non-OptionField objects/arrays are recursed into.
func collapseOptionFields(jsonStr string) string {
	var v any
	if json.Unmarshal([]byte(jsonStr), &v) != nil {
		return jsonStr
	}
	out, err := json.Marshal(collapseValue(v))
	if err != nil {
		return jsonStr
	}
	return string(out)
}

func collapseValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		if sel, ok := optionFieldSelection(x); ok {
			return sel
		}
		for k, val := range x {
			x[k] = collapseValue(val)
		}
		return x
	case []any:
		for i, val := range x {
			x[i] = collapseValue(val)
		}
		return x
	default:
		return v
	}
}

// optionFieldSelection reports whether m is an OptionField (non-empty, every
// value an object carrying a "selected" flag) and, if so, returns the comma-
// joined selected option keys (sorted for determinism; single-select — the
// dominant case — yields exactly the one key).
func optionFieldSelection(m map[string]any) (string, bool) {
	if len(m) == 0 {
		return "", false
	}
	for _, val := range m {
		obj, ok := val.(map[string]any)
		if !ok {
			return "", false
		}
		if _, has := obj["selected"]; !has {
			return "", false
		}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	selected := make([]string, 0, len(keys))
	for _, k := range keys {
		if isSelected(m[k].(map[string]any)["selected"]) {
			selected = append(selected, k)
		}
	}
	return strings.Join(selected, ","), true
}

func isSelected(v any) bool {
	switch s := v.(type) {
	case float64:
		return s != 0
	case json.Number:
		return s.String() != "0" && s.String() != ""
	case string:
		return s == "1" || s == "true"
	case bool:
		return s
	}
	return false
}

func (r *objectResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m objectModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	module, controller := m.Module.ValueString(), m.Controller.ValueString()
	var p string
	if m.Singleton.ValueBool() {
		p = cmdPath(module, controller, "get", "")
	} else {
		p = cmdPath(module, controller, "get"+itemSuffix(m), m.UUID.ValueString())
	}
	raw, err := r.client.Get(p)
	if err != nil {
		if opnsense.NotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("OPNsense read failed", err.Error())
		return
	}
	obj, ok := unwrap(envelopeKey(m), raw)
	if !ok {
		// Empty/absent envelope — the item no longer exists.
		resp.State.RemoveResource(ctx)
		return
	}
	// Normalize OptionField structures to their comma-string form BEFORE splitting
	// the object into per-key fragments, so each field's stored value already
	// matches what config declares (0-diff). Then project the live object down to the
	// MANAGED keys — those already in prior state — so state tracks only the declared
	// keys and a steady-state plan diffs per key with NO `→ null`. (A NestedType map's
	// planned key set must equal config's, so unmanaged keys must not live in state.)
	// On a fresh import (no prior keys) store the full object, so a subset config
	// first drops the unmanaged keys once (migration-style) and then settles to 0-diff.
	full, perr := objectToBody([]byte(collapseOptionFields(obj)))
	if perr != nil {
		resp.Diagnostics.AddError("OPNsense read: invalid JSON from device", perr.Error())
		return
	}
	managed, dmk := bodyMap(ctx, m.Body)
	resp.Diagnostics.Append(dmk...)
	if resp.Diagnostics.HasError() {
		return
	}
	stored := full
	if len(managed) > 0 {
		stored = make(map[string]string, len(managed))
		for k := range managed {
			if v, ok := full[k]; ok {
				stored[k] = v
			}
		}
	}
	bv, db := tfBody(ctx, stored)
	resp.Diagnostics.Append(db...)
	if resp.Diagnostics.HasError() {
		return
	}
	m.Body = bv
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *objectResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var m objectModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var prior objectModel
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// The planned `body` map is either the full prior object (subsetSuppressMap kept
	// unmanaged + subset-matched keys) or carries a genuinely-changed declared key —
	// that whole map is what we STORE. But the wire write must carry only the keys
	// that actually changed: OPNsense `set` merges the delta into the live item, and
	// re-sending device read-only/stat fields (counters, last_updated,
	// current_items…) or an unchanged field risks validation errors. Compute the
	// delta = planned keys whose value differs from prior. An empty delta is a true
	// no-op — skip the write (and the reconfigure) entirely.
	planBM, dp := bodyMap(ctx, m.Body)
	resp.Diagnostics.Append(dp...)
	priorBM, dpr := bodyMap(ctx, prior.Body)
	resp.Diagnostics.Append(dpr...)
	if resp.Diagnostics.HasError() {
		return
	}
	delta := map[string]string{}
	for k, pv := range planBM {
		if ov, ok := priorBM[k]; !ok || !jsonEqual(json.RawMessage(pv), json.RawMessage(ov)) {
			delta[k] = pv
		}
	}
	if len(delta) == 0 {
		resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
		return
	}
	body, jerr := bodyToJSON(delta)
	if jerr != nil {
		resp.Diagnostics.AddError("OPNsense update: cannot encode delta", jerr.Error())
		return
	}
	module, controller := m.Module.ValueString(), m.Controller.ValueString()
	payload, err := wrap(envelopeKey(m), body)
	if err != nil {
		resp.Diagnostics.AddError("OPNsense update: failed to build payload", err.Error())
		return
	}
	var p, setCmd string
	if m.Singleton.ValueBool() {
		setCmd = "set"
		p = cmdPath(module, controller, "set", "")
	} else {
		setCmd = setVerb(m)
		p = cmdPath(module, controller, setCmd, m.UUID.ValueString())
	}
	raw, err := r.client.Post(p, payload)
	if err != nil {
		resp.Diagnostics.AddError("OPNsense update failed", err.Error())
		return
	}
	if _, err := checkResult(setCmd, raw); err != nil {
		resp.Diagnostics.AddError("OPNsense update failed", err.Error())
		return
	}
	if err := r.reconfigure(m); err != nil {
		resp.Diagnostics.AddError("OPNsense reconfigure failed", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *objectResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m objectModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	module, controller := m.Module.ValueString(), m.Controller.ValueString()
	if m.Singleton.ValueBool() {
		// Settings singletons cannot be deleted; just drop from state.
		return
	}
	delCmd := "del" + itemSuffix(m)
	raw, err := r.client.Post(cmdPath(module, controller, delCmd, m.UUID.ValueString()), nil)
	if err != nil {
		if opnsense.NotFound(err) {
			return // already gone
		}
		resp.Diagnostics.AddError("OPNsense delete failed", err.Error())
		return
	}
	if _, err := checkResult(delCmd, raw); err != nil {
		resp.Diagnostics.AddError("OPNsense delete failed", err.Error())
		return
	}
	if err := r.reconfigure(m); err != nil {
		resp.Diagnostics.AddError("OPNsense reconfigure failed", err.Error())
	}
}

func (r *objectResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	// Import id is a slash-delimited address; trailing `|`-fields carry the
	// operational hints (positional) so imported state matches config (→ 0-diff):
	//   <module>/<controller>[/<uuid>][|<reconfigure>[|<item_suffix>[|<envelope>[|<set_command>]]]]
	// A two-segment address (no uuid) is a singleton; three segments is a
	// collection item. Plugin items (os-haproxy/os-acme) pass item_suffix +
	// envelope, e.g. `haproxy/settings/<uuid>|haproxy/service/reconfigure|Server|server`.
	// Body is populated on the following Read.
	pipeParts := strings.Split(req.ID, "|")
	idPart := pipeParts[0]
	pipeField := func(i int) string {
		if i < len(pipeParts) {
			return strings.TrimSpace(pipeParts[i])
		}
		return ""
	}
	reconf, itemSfx, envel, setCmd := pipeField(1), pipeField(2), pipeField(3), pipeField(4)
	segs := strings.Split(strings.Trim(idPart, "/"), "/")
	if len(segs) < 2 || len(segs) > 3 {
		resp.Diagnostics.AddError("Invalid import id",
			"expected `<module>/<controller>` (singleton) or `<module>/<controller>/<uuid>` (item), "+
				"optionally `|<reconfigure>`; got: "+req.ID)
		return
	}
	module, controller := segs[0], segs[1]
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("module"), module)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("controller"), controller)...)
	if len(segs) == 3 {
		uuid := segs[2]
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("uuid"), uuid)...)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("singleton"), false)...)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), module+"/"+controller+"/"+uuid)...)
	} else {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("uuid"), "")...)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("singleton"), true)...)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), module+"/"+controller)...)
	}
	setStrOrNull := func(attr, val string) {
		if val != "" {
			resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(attr), val)...)
		} else {
			resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(attr), types.StringNull())...)
		}
	}
	setStrOrNull("reconfigure", reconf)
	setStrOrNull("item_suffix", itemSfx)
	setStrOrNull("set_command", setCmd)
	setStrOrNull("envelope", envel)
	// body is Computed; the following Read populates it with the full live object.
	empty, _ := tfBody(ctx, map[string]string{})
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("body"), empty)...)
}

// objectModelV0 is the pre-v1 state shape: `body` was a single JSON string
// holding the full (OptionField-collapsed) device object. See UpgradeState.
type objectModelV0 struct {
	ID          types.String `tfsdk:"id"`
	Module      types.String `tfsdk:"module"`
	Controller  types.String `tfsdk:"controller"`
	UUID        types.String `tfsdk:"uuid"`
	Singleton   types.Bool   `tfsdk:"singleton"`
	Reconfigure types.String `tfsdk:"reconfigure"`
	ItemSuffix  types.String `tfsdk:"item_suffix"`
	SetCommand  types.String `tfsdk:"set_command"`
	Envelope    types.String `tfsdk:"envelope"`
	Body        types.String `tfsdk:"body"`
	MatchKeys   types.List   `tfsdk:"match_keys"`
}

// UpgradeState migrates v0 state (JSON-string `body`) to v1 (map `body`): the
// stored full-object JSON string (already OptionField-collapsed by the v0 Read)
// is parsed into one map entry per top-level key, each value the compact JSON of
// that field. The subset plan modifier then keeps every key at prior on the next
// plan, so the migration is 0-diff (no reconcile apply) and no unmanaged key
// churns.
func (r *objectResource) UpgradeState(ctx context.Context) map[int64]resource.StateUpgrader {
	return map[int64]resource.StateUpgrader{
		0: {
			PriorSchema: &schema.Schema{
				Attributes: map[string]schema.Attribute{
					"id":          schema.StringAttribute{Computed: true},
					"module":      schema.StringAttribute{Required: true},
					"controller":  schema.StringAttribute{Required: true},
					"uuid":        schema.StringAttribute{Computed: true},
					"singleton":   schema.BoolAttribute{Optional: true, Computed: true},
					"reconfigure": schema.StringAttribute{Optional: true},
					"item_suffix": schema.StringAttribute{Optional: true},
					"set_command": schema.StringAttribute{Optional: true},
					"envelope":    schema.StringAttribute{Optional: true},
					"body":        schema.StringAttribute{Required: true},
					"match_keys":  schema.ListAttribute{Optional: true, ElementType: types.StringType},
				},
			},
			StateUpgrader: func(ctx context.Context, req resource.UpgradeStateRequest, resp *resource.UpgradeStateResponse) {
				var old objectModelV0
				resp.Diagnostics.Append(req.State.Get(ctx, &old)...)
				if resp.Diagnostics.HasError() {
					return
				}
				bm, err := objectToBody([]byte(old.Body.ValueString()))
				if err != nil {
					resp.Diagnostics.AddError("OPNsense state upgrade: invalid v0 body JSON", err.Error())
					return
				}
				bv, d := tfBody(ctx, bm)
				resp.Diagnostics.Append(d...)
				if resp.Diagnostics.HasError() {
					return
				}
				resp.Diagnostics.Append(resp.State.Set(ctx, &objectModel{
					ID:          old.ID,
					Module:      old.Module,
					Controller:  old.Controller,
					UUID:        old.UUID,
					Singleton:   old.Singleton,
					Reconfigure: old.Reconfigure,
					ItemSuffix:  old.ItemSuffix,
					SetCommand:  old.SetCommand,
					Envelope:    old.Envelope,
					Body:        bv,
					MatchKeys:   old.MatchKeys,
				})...)
			},
		},
	}
}

// ---------------------------------------------------------------------------
// requiresReplaceBool — RequiresReplace for the singleton flag (it selects the
// command family; flipping it changes the resource identity).
// ---------------------------------------------------------------------------

type requiresReplaceBool struct{}

func (requiresReplaceBool) Description(context.Context) string {
	return "Changing `singleton` forces resource replacement."
}
func (requiresReplaceBool) MarkdownDescription(context.Context) string {
	return (requiresReplaceBool{}).Description(nil)
}
func (requiresReplaceBool) PlanModifyBool(_ context.Context, req planmodifier.BoolRequest, resp *planmodifier.BoolResponse) {
	if req.StateValue.IsNull() || req.PlanValue.IsNull() || req.PlanValue.IsUnknown() {
		return
	}
	if req.StateValue.ValueBool() != req.PlanValue.ValueBool() {
		resp.RequiresReplace = true
	}
}

// ---------------------------------------------------------------------------
// subset plan modifier (map) — reconcile the declared managed keys against the
// prior device object held in state, PER KEY. Because `body` is a NestedType map,
// Terraform validates the plan element-by-element, so keeping some elements at
// their prior value while taking others from config is legal (each planned[k] is
// either config[k] or prior[k]) — the per-element merge a monolithic string
// forbade (there core rejects any whole-value that is neither config nor the
// exact prior). The planned body is EXACTLY the declared keys (Read projects state
// down to them so unmanaged keys never render →null); a declared key that matches
// the live value — a value-subset, or a comma-list multi-value field reordered —
// stays at prior (0-diff adoption/import/upgrade); and only a genuinely-changed
// declared key surfaces, one key at a time. The wire write (Update) then carries
// only those changed keys, so OPNsense `set` merges the delta and no unmanaged
// field is ever cleared on the device.
// ---------------------------------------------------------------------------

type subsetSuppressMap struct{}

func (subsetSuppressMap) Description(context.Context) string {
	return "Keep unmanaged and subset-matched keys at their prior value; diff only genuinely-changed declared keys."
}
func (subsetSuppressMap) MarkdownDescription(context.Context) string {
	return (subsetSuppressMap{}).Description(nil)
}

func (subsetSuppressMap) PlanModifyMap(ctx context.Context, req planmodifier.MapRequest, resp *planmodifier.MapResponse) {
	if req.StateValue.IsNull() || req.StateValue.IsUnknown() {
		return // create — nothing to reconcile against
	}
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	prior, dp := bodyMap(ctx, req.StateValue)
	cfg, dc := bodyMap(ctx, req.ConfigValue)
	resp.Diagnostics.Append(dp...)
	resp.Diagnostics.Append(dc...)
	if resp.Diagnostics.HasError() {
		return
	}
	mv, d := tfBody(ctx, reconcileBody(prior, cfg))
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.PlanValue = mv
}

// reconcileBody produces the planned body: exactly the DECLARED (config) keys —
// never the unmanaged ones — so the map's key set equals config's (Terraform
// rejects a planned map whose element count differs from config; unmanaged keys
// are kept out of state by Read's projection, so they never render `→ null` on a
// steady-state plan). For each declared key it keeps the prior value when the
// config value denotes no real change (bodyKeep — a value-subset, or a comma-list
// multi-value field reordered to the same set), else it takes the config value.
// Each planned[k] is therefore config[k] or prior[k] — which a NestedType map
// validates PER ELEMENT (a plain map(string) would be rejected whole-value).
func reconcileBody(prior, cfg map[string]string) map[string]string {
	out := make(map[string]string, len(cfg))
	for k, cv := range cfg {
		if pv, ok := prior[k]; ok && bodyKeep(cv, pv) {
			out[k] = pv
		} else {
			out[k] = cv
		}
	}
	return out
}

// bodyKeep reports whether the declared config value cv denotes no real change
// from the prior value pv, so the managed key should keep prior (0-diff). A value
// matches when it is set-equal as a comma-list multi-value field (fieldEqual, so a
// pure reorder of a WG peer's `tunneladdress` or a rule's `interface` list is not
// drift) OR a recursive value-subset of prior (subsetRaw, so a thin declared array
// element that omits server-assigned metadata still matches its live counterpart).
// A genuine membership/value change matches neither and takes config.
func bodyKeep(cv, pv string) bool {
	c, p := json.RawMessage(cv), json.RawMessage(pv)
	return fieldEqual(c, p) || subsetRaw(c, p)
}

// subsetRaw decodes two raw JSON values and reports whether cfg is a recursive
// value-subset of prior. This lets a declared array element that omits
// server-assigned metadata (e.g. a haproxy backend server declaring only
// name/address/port while the device adds id/weight/ssl) still match its live
// counterpart, so the managed key stays 0-diff.
func subsetRaw(cfg, prior json.RawMessage) bool {
	var cv, pv any
	if json.Unmarshal(cfg, &cv) != nil || json.Unmarshal(prior, &pv) != nil {
		return false
	}
	return subsetValue(cv, pv)
}

// subsetValue reports whether the decoded config value is a recursive value-subset
// of the decoded prior value. Objects: every cfg key must subset-match prior's.
// Arrays: equal length, element-wise subset. Scalars: fieldEqual (so a nested
// comma-list is compared as an unordered set), else structural equality.
func subsetValue(cfg, prior any) bool {
	switch c := cfg.(type) {
	case map[string]any:
		p, ok := prior.(map[string]any)
		if !ok {
			return false
		}
		for k, cval := range c {
			pval, ok := p[k]
			if !ok || !subsetValue(cval, pval) {
				return false
			}
		}
		return true
	case []any:
		p, ok := prior.([]any)
		if !ok || len(p) != len(c) {
			return false
		}
		for i := range c {
			if !subsetValue(c[i], p[i]) {
				return false
			}
		}
		return true
	case string:
		// Compare scalars via fieldEqual so a nested comma-list value is treated as
		// an unordered set, matching the top-level set-compare semantics.
		if ps, ok := prior.(string); ok {
			cb, _ := json.Marshal(c)
			pb, _ := json.Marshal(ps)
			return fieldEqual(cb, pb)
		}
		return false
	default:
		return reflect.DeepEqual(cfg, prior)
	}
}

// jsonEqual compares two raw JSON values structurally (object-key-order
// insensitive), so a re-serialization difference is not mistaken for a change.
func jsonEqual(a, b json.RawMessage) bool {
	var av, bv any
	if json.Unmarshal(a, &av) != nil || json.Unmarshal(b, &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

// fieldEqual compares two raw JSON field values structurally, treating a
// comma-separated multi-value string as an UNORDERED set. OPNsense stores
// multi-select fields — a WireGuard peer's `tunneladdress` allowed-IPs, a rule's
// `interface` list, etc. — as a comma-joined string whose element order is NOT
// significant. Comparing them by raw string makes a pure reorder (netbox emitting
// the members in a different order than the device stores them) look like drift
// and churn every plan. Set-comparing them suppresses that while a genuine
// membership change (different elements) still compares unequal.
func fieldEqual(a, b json.RawMessage) bool {
	var av, bv any
	if json.Unmarshal(a, &av) != nil || json.Unmarshal(b, &bv) != nil {
		return false
	}
	if as, ok := av.(string); ok {
		if bs, ok := bv.(string); ok {
			if eq, applies := setListEqual(as, bs); applies {
				return eq
			}
		}
	}
	return reflect.DeepEqual(av, bv)
}

// setListEqual reports whether two comma-separated multi-value strings denote the
// same unordered set. applies is false when either side is a single scalar (no
// comma), so the caller falls back to a strict comparison — a lone value like an
// interface symbol or a single CIDR is never re-interpreted as a set.
func setListEqual(a, b string) (equal, applies bool) {
	if !strings.Contains(a, ",") || !strings.Contains(b, ",") {
		return false, false
	}
	as, bs := splitSorted(a), splitSorted(b)
	if len(as) != len(bs) {
		return false, true
	}
	for i := range as {
		if as[i] != bs[i] {
			return false, true
		}
	}
	return true, true
}

// splitSorted splits a comma-separated string into trimmed, lexically-sorted parts.
func splitSorted(s string) []string {
	parts := strings.Split(s, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	sort.Strings(parts)
	return parts
}

// compactJSON re-serializes raw JSON in compact, key-sorted-by-encoder form.
func compactJSON(raw []byte) (string, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", err
	}
	out, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(out), nil
}
