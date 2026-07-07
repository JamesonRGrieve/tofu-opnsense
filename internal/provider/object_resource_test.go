// SPDX-License-Identifier: AGPL-3.0-or-later

package provider

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
)

func sortedBodyKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// reconcileBody produces the planned body: EXACTLY the declared (config) keys (a
// NestedType map's planned key set must equal config's — unmanaged keys are
// dropped, and kept out of state by Read's projection). For each declared key it
// keeps the prior value on a bodyKeep match (a recursive value-subset, or a
// comma-list reordered to the same set), else takes config. Each planned[k] is
// config[k] or prior[k] — legal per element for a NestedType map. The comma-list
// set-compare is the hard-won WG/rule reorder fix; do not regress it.
func TestReconcileBody(t *testing.T) {
	cases := []struct {
		name       string
		prior, cfg map[string]string
		want       map[string]string
	}{
		{
			name:  "config subset — declared keys keep prior; unmanaged NOT in result (dropped)",
			prior: map[string]string{"enabled": `"1"`, "name": `"lab_hosts"`, "type": `"host"`, "content": `"10.0.0.1"`, "description": `"lab"`},
			cfg:   map[string]string{"name": `"lab_hosts"`, "content": `"10.0.0.1"`},
			want:  map[string]string{"name": `"lab_hosts"`, "content": `"10.0.0.1"`},
		},
		{
			name:  "declared scalar changed — that key takes config; only declared keys present",
			prior: map[string]string{"enabled": `"1"`, "name": `"lab_hosts-OLD"`, "content": `"10.0.0.1"`},
			cfg:   map[string]string{"name": `"lab_hosts"`, "content": `"10.0.0.1"`},
			want:  map[string]string{"name": `"lab_hosts"`, "content": `"10.0.0.1"`},
		},
		{
			name:  "thin declared array element subset of live (server metadata) — key kept at prior full value",
			prior: map[string]string{"name": `"p"`, "servers": `[{"name":"s","address":"1.1.1.1","port":"80","id":0,"weight":1}]`},
			cfg:   map[string]string{"name": `"p"`, "servers": `[{"name":"s","address":"1.1.1.1","port":"80"}]`},
			want:  map[string]string{"name": `"p"`, "servers": `[{"name":"s","address":"1.1.1.1","port":"80","id":0,"weight":1}]`},
		},
		{
			name:  "comma-list value reordered (same set) — key kept at prior; unmanaged dropped",
			prior: map[string]string{"name": `"peer"`, "tunneladdress": `"192.168.1.0/24,192.168.255.129/32,203.0.113.0/25"`},
			cfg:   map[string]string{"tunneladdress": `"192.168.255.129/32,192.168.1.0/24,203.0.113.0/25"`},
			want:  map[string]string{"tunneladdress": `"192.168.1.0/24,192.168.255.129/32,203.0.113.0/25"`},
		},
		{
			name:  "comma-list value with different members — that key takes config (genuine change)",
			prior: map[string]string{"tunneladdress": `"192.168.1.0/24,192.168.2.0/24"`},
			cfg:   map[string]string{"tunneladdress": `"192.168.1.0/24,192.168.2.0/24,192.168.3.0/24"`},
			want:  map[string]string{"tunneladdress": `"192.168.1.0/24,192.168.2.0/24,192.168.3.0/24"`},
		},
		{
			name:  "newly declared key not on device — taken from config",
			prior: map[string]string{"name": `"p"`},
			cfg:   map[string]string{"name": `"p"`, "description": `"added"`},
			want:  map[string]string{"name": `"p"`, "description": `"added"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := reconcileBody(tc.prior, tc.cfg)
			if len(got) != len(tc.want) {
				t.Fatalf("reconcileBody() keys=%v, want=%v", sortedBodyKeys(got), sortedBodyKeys(tc.want))
			}
			for k, wv := range tc.want {
				gv, ok := got[k]
				if !ok || !jsonEqual(json.RawMessage(gv), json.RawMessage(wv)) {
					t.Fatalf("reconcileBody()[%q] = %q, want %q", k, gv, wv)
				}
			}
		})
	}
}

// objectToBody splits a full object into per-key JSON fragments; bodyToJSON
// reassembles them type-exactly. The round-trip must be structurally identical,
// and bodyToJSON must reject a non-JSON value.
func TestObjectBodyRoundTrip(t *testing.T) {
	full := `{"name":"web","enabled":"1","weight":5,"active":true,"servers":[{"name":"s","port":"80"}]}`
	bm, err := objectToBody([]byte(full))
	if err != nil {
		t.Fatalf("objectToBody: %v", err)
	}
	for k, want := range map[string]string{"name": `"web"`, "enabled": `"1"`, "weight": `5`, "active": `true`} {
		if !jsonEqual(json.RawMessage(bm[k]), json.RawMessage(want)) {
			t.Fatalf("objectToBody[%q] = %q, want %q", k, bm[k], want)
		}
	}
	out, err := bodyToJSON(bm)
	if err != nil {
		t.Fatalf("bodyToJSON: %v", err)
	}
	if !jsonEqual(json.RawMessage(out), json.RawMessage(full)) {
		t.Fatalf("round-trip mismatch:\n got  %s\n want %s", out, full)
	}
	if _, err := bodyToJSON(map[string]string{"bad": `not-json`}); err == nil {
		t.Fatalf("bodyToJSON should reject a non-JSON value")
	}
}

func TestCollapseOptionFields(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "single-select option field -> selected key (numeric selected)",
			in:   `{"ipprotocol":{"inet":{"value":"IPv4","selected":1},"inet6":{"value":"IPv6","selected":0}},"name":"gw"}`,
			want: `{"ipprotocol":"inet","name":"gw"}`,
		},
		{
			name: "string selected flag",
			in:   `{"type":{"network":{"value":"Network","selected":"1"},"host":{"value":"Host","selected":"0"}}}`,
			want: `{"type":"network"}`,
		},
		{
			name: "multi-select -> comma-joined sorted keys",
			in:   `{"iface":{"opt5":{"value":"B","selected":1},"opt2":{"value":"A","selected":1},"wan":{"value":"W","selected":0}}}`,
			want: `{"iface":"opt2,opt5"}`,
		},
		{
			name: "none selected -> empty string",
			in:   `{"iface":{"wan":{"value":"W","selected":0},"lan":{"value":"L","selected":0}}}`,
			want: `{"iface":""}`,
		},
		{
			name: "plain string fields untouched",
			in:   `{"name":"x","content":"10.0.0.0/24"}`,
			want: `{"content":"10.0.0.0/24","name":"x"}`,
		},
		{
			name: "non-option nested object recursed, not collapsed",
			in:   `{"opt":{"a":{"value":"A"},"b":{"value":"B"}}}`,
			want: `{"opt":{"a":{"value":"A"},"b":{"value":"B"}}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := collapseOptionFields(tc.in)
			// compare structurally (key order from map marshal is non-deterministic)
			var g, w any
			if err := json.Unmarshal([]byte(got), &g); err != nil {
				t.Fatalf("output not JSON: %s", got)
			}
			_ = json.Unmarshal([]byte(tc.want), &w)
			if !reflect.DeepEqual(g, w) {
				t.Fatalf("collapseOptionFields() = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestCmdPath(t *testing.T) {
	cases := []struct {
		module, controller, command, uuid string
		want                              string
	}{
		{"firewall", "alias", "addItem", "", "/firewall/alias/addItem"},
		{"firewall", "alias", "getItem", "abc-123", "/firewall/alias/getItem/abc-123"},
		{"unbound", "general", "get", "", "/unbound/general/get"},
		{"/firewall/", "/filter/", "setItem", "u1", "/firewall/filter/setItem/u1"},
	}
	for _, tc := range cases {
		if got := cmdPath(tc.module, tc.controller, tc.command, tc.uuid); got != tc.want {
			t.Errorf("cmdPath(%q,%q,%q,%q) = %q, want %q", tc.module, tc.controller, tc.command, tc.uuid, got, tc.want)
		}
	}
}

func TestWrap(t *testing.T) {
	got, err := wrap("alias", []byte(`{"name":"lab","content":"10.0.0.1"}`))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"alias":{"name":"lab","content":"10.0.0.1"}}`
	if string(got) != want {
		t.Fatalf("wrap = %q, want %q", string(got), want)
	}
}

func TestAliasContentToNewlines(t *testing.T) {
	// alias: multi-entry comma content is rewritten to newline-separated on write
	// (OPNsense setItem validates the whole field as one host otherwise).
	got, _ := wrap("alias", []byte(`{"name":"m","content":"a.com,b.com,c.com"}`))
	var env map[string]map[string]string
	if err := json.Unmarshal(got, &env); err != nil {
		t.Fatal(err)
	}
	if env["alias"]["content"] != "a.com\nb.com\nc.com" {
		t.Fatalf("alias content = %q, want newline-separated", env["alias"]["content"])
	}
	// non-alias controller: content left untouched (commas are valid there).
	got2, _ := wrap("rule", []byte(`{"content":"a,b"}`))
	var env2 map[string]map[string]string
	if err := json.Unmarshal(got2, &env2); err != nil {
		t.Fatal(err)
	}
	if env2["rule"]["content"] != "a,b" {
		t.Fatalf("non-alias content should be unchanged, got %q", env2["rule"]["content"])
	}
	// alias single entry (no comma): unchanged.
	got3, _ := wrap("alias", []byte(`{"content":"only.com"}`))
	var env3 map[string]map[string]string
	if err := json.Unmarshal(got3, &env3); err != nil {
		t.Fatal(err)
	}
	if env3["alias"]["content"] != "only.com" {
		t.Fatalf("single-entry alias content changed: %q", env3["alias"]["content"])
	}
}

func TestUnwrap(t *testing.T) {
	cases := []struct {
		name       string
		controller string
		raw        string
		wantOK     bool
		wantObj    string
	}{
		{
			name:       "getItem envelope unwraps to compact object",
			controller: "alias",
			raw:        `{"alias":{"name":"lab","enabled":"1","content":"10.0.0.1"}}`,
			wantOK:     true,
			wantObj:    `{"content":"10.0.0.1","enabled":"1","name":"lab"}`,
		},
		{
			name:       "singleton get envelope unwraps",
			controller: "general",
			raw:        `{"general":{"enabled":"1","port":"53"}}`,
			wantOK:     true,
			wantObj:    `{"enabled":"1","port":"53"}`,
		},
		{
			name:       "missing uuid returns empty top object — not found",
			controller: "alias",
			raw:        `[]`,
			wantOK:     false,
		},
		{
			name:       "envelope present but empty node — not found",
			controller: "alias",
			raw:        `{"alias":{}}`,
			wantOK:     false,
		},
		{
			name:       "wrong controller key — not found",
			controller: "alias",
			raw:        `{"filter":{"name":"x"}}`,
			wantOK:     false,
		},
		{
			name:       "invalid JSON — not found",
			controller: "alias",
			raw:        `not json`,
			wantOK:     false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj, ok := unwrap(tc.controller, []byte(tc.raw))
			if ok != tc.wantOK {
				t.Fatalf("unwrap ok = %v, want %v", ok, tc.wantOK)
			}
			if ok && obj != tc.wantObj {
				t.Fatalf("unwrap obj = %q, want %q", obj, tc.wantObj)
			}
		})
	}
}

func TestCheckResult(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		wantUUID string
		wantErr  bool
	}{
		{name: "addItem saved with uuid", raw: `{"result":"saved","uuid":"abc-123"}`, wantUUID: "abc-123"},
		{name: "setItem saved no uuid", raw: `{"result":"saved"}`, wantUUID: ""},
		{name: "delItem deleted", raw: `{"result":"deleted"}`, wantUUID: ""},
		{name: "reconfigure status ok (no result key)", raw: `{"status":"ok"}`, wantUUID: ""},
		{name: "failed with validations", raw: `{"result":"failed","validations":{"alias.name":"required"}}`, wantErr: true},
		{name: "failed bare", raw: `{"result":"failed"}`, wantErr: true},
		{name: "not found", raw: `{"result":"not found"}`, wantErr: true},
		{name: "invalid JSON", raw: `boom`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uuid, err := checkResult("op", []byte(tc.raw))
			if (err != nil) != tc.wantErr {
				t.Fatalf("checkResult err = %v, wantErr %v", err, tc.wantErr)
			}
			if err == nil && uuid != tc.wantUUID {
				t.Fatalf("checkResult uuid = %q, want %q", uuid, tc.wantUUID)
			}
		})
	}
}

func TestItemSuffix(t *testing.T) {
	cases := []struct {
		name string
		m    objectModel
		want string
	}{
		{"unset → base model Item", objectModel{ItemSuffix: types.StringNull()}, "Item"},
		{"empty string → Item", objectModel{ItemSuffix: types.StringValue("")}, "Item"},
		{"os-haproxy server", objectModel{ItemSuffix: types.StringValue("Server")}, "Server"},
		{"os-acme certificate", objectModel{ItemSuffix: types.StringValue("Certificate")}, "Certificate"},
		{"sentinel none → bare", objectModel{ItemSuffix: types.StringValue("none")}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := itemSuffix(tc.m); got != tc.want {
				t.Fatalf("itemSuffix() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSetVerb(t *testing.T) {
	cases := []struct {
		name string
		m    objectModel
		want string
	}{
		{"default base model → setItem", objectModel{ItemSuffix: types.StringNull(), SetCommand: types.StringNull()}, "setItem"},
		{"suffix → set<Suffix>", objectModel{ItemSuffix: types.StringValue("Server"), SetCommand: types.StringNull()}, "setServer"},
		{"bare sentinel → set", objectModel{ItemSuffix: types.StringValue("none"), SetCommand: types.StringNull()}, "set"},
		{"override → verbatim (os-acme update)", objectModel{ItemSuffix: types.StringValue("none"), SetCommand: types.StringValue("update")}, "update"},
		{"override wins over suffix", objectModel{ItemSuffix: types.StringValue("Server"), SetCommand: types.StringValue("update")}, "update"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := setVerb(tc.m); got != tc.want {
				t.Fatalf("setVerb() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestBareVerbPaths exercises the bare-verb controllers: os-acme (add/get/del
// bare, update for set) and core IPsec VTI (add/get/set/del bare).
func TestBareVerbPaths(t *testing.T) {
	acme := objectModel{
		Module:     types.StringValue("acmeclient"),
		Controller: types.StringValue("accounts"),
		ItemSuffix: types.StringValue("none"),
		Envelope:   types.StringValue("account"),
		SetCommand: types.StringValue("update"),
	}
	am, ac := acme.Module.ValueString(), acme.Controller.ValueString()
	if got := cmdPath(am, ac, "add"+itemSuffix(acme), ""); got != "/acmeclient/accounts/add" {
		t.Errorf("acme add path = %q", got)
	}
	if got := cmdPath(am, ac, "get"+itemSuffix(acme), "u1"); got != "/acmeclient/accounts/get/u1" {
		t.Errorf("acme get path = %q", got)
	}
	if got := cmdPath(am, ac, setVerb(acme), "u1"); got != "/acmeclient/accounts/update/u1" {
		t.Errorf("acme set(update) path = %q", got)
	}
	if got := cmdPath(am, ac, "del"+itemSuffix(acme), "u1"); got != "/acmeclient/accounts/del/u1" {
		t.Errorf("acme del path = %q", got)
	}
	if w, _ := wrap(envelopeKey(acme), []byte(`{"name":"le"}`)); string(w) != `{"account":{"name":"le"}}` {
		t.Errorf("acme wrap = %q", string(w))
	}

	vti := objectModel{
		Module:     types.StringValue("ipsec"),
		Controller: types.StringValue("vti"),
		ItemSuffix: types.StringValue("none"),
		Envelope:   types.StringValue("vti"),
	}
	vm, vc := vti.Module.ValueString(), vti.Controller.ValueString()
	if got := cmdPath(vm, vc, "add"+itemSuffix(vti), ""); got != "/ipsec/vti/add" {
		t.Errorf("vti add path = %q", got)
	}
	if got := cmdPath(vm, vc, setVerb(vti), "u1"); got != "/ipsec/vti/set/u1" {
		t.Errorf("vti set path = %q", got)
	}
}

func TestEnvelopeKey(t *testing.T) {
	cases := []struct {
		name string
		m    objectModel
		want string
	}{
		{"unset → controller (base model)", objectModel{Controller: types.StringValue("alias"), Envelope: types.StringNull()}, "alias"},
		{"empty → controller", objectModel{Controller: types.StringValue("settings"), Envelope: types.StringValue("")}, "settings"},
		{"override → item noun (haproxy server)", objectModel{Controller: types.StringValue("settings"), Envelope: types.StringValue("server")}, "server"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := envelopeKey(tc.m); got != tc.want {
				t.Fatalf("envelopeKey() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestPluginVerbPaths exercises the full os-haproxy contract: the computed
// add/get/set/del<Suffix> verbs and the item-noun envelope (NOT the controller).
func TestPluginVerbPaths(t *testing.T) {
	m := objectModel{
		Module:     types.StringValue("haproxy"),
		Controller: types.StringValue("settings"),
		ItemSuffix: types.StringValue("Server"),
		Envelope:   types.StringValue("server"),
	}
	module, controller := m.Module.ValueString(), m.Controller.ValueString()

	if got := cmdPath(module, controller, "add"+itemSuffix(m), ""); got != "/haproxy/settings/addServer" {
		t.Errorf("addServer path = %q", got)
	}
	if got := cmdPath(module, controller, "get"+itemSuffix(m), "u1"); got != "/haproxy/settings/getServer/u1" {
		t.Errorf("getServer path = %q", got)
	}
	if got := cmdPath(module, controller, "set"+itemSuffix(m), "u1"); got != "/haproxy/settings/setServer/u1" {
		t.Errorf("setServer path = %q", got)
	}
	if got := cmdPath(module, controller, "del"+itemSuffix(m), "u1"); got != "/haproxy/settings/delServer/u1" {
		t.Errorf("delServer path = %q", got)
	}
	// Envelope wraps under the item noun, not the controller.
	wrapped, err := wrap(envelopeKey(m), []byte(`{"name":"web1","address":"10.0.0.1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(wrapped) != `{"server":{"name":"web1","address":"10.0.0.1"}}` {
		t.Errorf("wrap envelope = %q", string(wrapped))
	}
	if obj, ok := unwrap(envelopeKey(m), []byte(`{"server":{"name":"web1","enabled":"1"}}`)); !ok || obj != `{"enabled":"1","name":"web1"}` {
		t.Errorf("unwrap envelope = %q ok=%v", obj, ok)
	}
}

func TestCompactJSON(t *testing.T) {
	out, err := compactJSON([]byte("{\n \"b\": 2,\n \"a\": 1\n}"))
	if err != nil {
		t.Fatal(err)
	}
	// json.Marshal of a map sorts keys; whitespace is removed.
	if out != `{"a":1,"b":2}` {
		t.Fatalf("compactJSON = %q", out)
	}
}

func TestRawToString(t *testing.T) {
	cases := map[string]struct {
		in   string
		want string
	}{
		"json string": {`"58"`, "58"},
		"number":      {`58`, "58"},
		"empty":       {``, ""},
		"bool":        {`true`, "true"},
		"quoted name": {`"lagg0"`, "lagg0"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if got := rawToString(json.RawMessage(c.in)); got != c.want {
				t.Fatalf("rawToString(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestMatchUUIDs(t *testing.T) {
	rows := []map[string]json.RawMessage{
		{"uuid": json.RawMessage(`"u-2"`), "tag": json.RawMessage(`"2"`), "if": json.RawMessage(`"lagg0"`)},
		{"uuid": json.RawMessage(`"u-58"`), "tag": json.RawMessage(`"58"`), "if": json.RawMessage(`"lagg0"`)},
		{"uuid": json.RawMessage(`"u-58-re0"`), "tag": json.RawMessage(`"58"`), "if": json.RawMessage(`"re0"`)},
	}
	tests := map[string]struct {
		decl map[string]json.RawMessage
		keys []string
		want []string
	}{
		"tag+if unique": {
			decl: map[string]json.RawMessage{"tag": json.RawMessage(`"58"`), "if": json.RawMessage(`"lagg0"`)},
			keys: []string{"tag", "if"},
			want: []string{"u-58"},
		},
		"tag alone is ambiguous across parents": {
			decl: map[string]json.RawMessage{"tag": json.RawMessage(`"58"`)},
			keys: []string{"tag"},
			want: []string{"u-58", "u-58-re0"},
		},
		"number vs string tag still matches": {
			decl: map[string]json.RawMessage{"tag": json.RawMessage(`2`), "if": json.RawMessage(`"lagg0"`)},
			keys: []string{"tag", "if"},
			want: []string{"u-2"},
		},
		"no match": {
			decl: map[string]json.RawMessage{"tag": json.RawMessage(`"99"`), "if": json.RawMessage(`"lagg0"`)},
			keys: []string{"tag", "if"},
			want: nil,
		},
	}
	for name, c := range tests {
		t.Run(name, func(t *testing.T) {
			got := matchUUIDs(rows, c.decl, c.keys)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("matchUUIDs = %v, want %v", got, c.want)
			}
		})
	}
}
