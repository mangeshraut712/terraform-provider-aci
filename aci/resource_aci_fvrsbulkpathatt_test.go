package aci

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ciscoecosystem/aci-go-client/v2/client"
	"github.com/ciscoecosystem/aci-go-client/v2/container"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

func bulkStaticPathFixtureClient(url string) *client.Client {
	c := client.NewClient(url, "fixture-user", client.Password("fixture-password"), client.MaxRetries(0))
	c.AuthToken = &client.Auth{Token: "fixture-token", Expiry: time.Now().Add(time.Hour)}
	return c
}

func TestIssue1463EmptyChildrenRefresh(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != "GET" || r.URL.Query().Get("target-subtree-class") != "fvRsPathAtt" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"totalCount":"0","imdata":[]}`)
	}))
	defer server.Close()
	c := bulkStaticPathFixtureClient(server.URL)
	d := schema.TestResourceDataRaw(t, resourceAciBulkStaticPath().Schema, map[string]interface{}{
		"application_epg_dn": "uni/tn-fixture/ap-fixture/epg-fixture",
		"static_path":        []interface{}{map[string]interface{}{"interface_dn": "topology/pod-1/paths-101/pathep-[eth1/60]", "encap": "vlan-1000"}},
	})
	d.SetId("uni/tn-fixture/ap-fixture/epg-fixture")
	diags := resourceAciBulkStaticPathRead(context.Background(), d, c)
	if diags.HasError() {
		t.Fatalf("empty binding refresh should succeed; got %v", diags)
	}
	if d.Id() != "uni/tn-fixture/ap-fixture/epg-fixture" {
		t.Fatal("empty children must retain the EPG identity")
	}
	if d.Get("static_path").(*schema.Set).Len() != 0 {
		t.Fatal("refresh must clear stale bindings")
	}
	if requests != 1 {
		t.Fatalf("requests=%d", requests)
	}
}

func TestBulkStaticPathRefreshKeepsSurvivingBindings(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"totalCount":"1","imdata":[{"fvRsPathAtt":{"attributes":{"tDn":"topology/pod-1/paths-102/pathep-[eth1/61]","encap":"vlan-2000","descr":"surviving","mode":"regular","instrImedcy":"lazy","primaryEncap":"unknown"}}}]}`)
	}))
	defer server.Close()
	c := bulkStaticPathFixtureClient(server.URL)
	d := schema.TestResourceDataRaw(t, resourceAciBulkStaticPath().Schema, map[string]interface{}{"application_epg_dn": "uni/tn-fixture/ap-fixture/epg-fixture"})
	d.SetId("uni/tn-fixture/ap-fixture/epg-fixture")
	if diags := resourceAciBulkStaticPathRead(context.Background(), d, c); diags.HasError() {
		t.Fatal(diags)
	}
	paths := d.Get("static_path").(*schema.Set).List()
	if len(paths) != 1 || paths[0].(map[string]interface{})["encap"] != "vlan-2000" {
		t.Fatalf("unexpected readback %v", paths)
	}
}

func TestBulkStaticPathRequestPreservesFailures(t *testing.T) {
	for _, tc := range []struct {
		name, method, body string
		status             int
	}{
		{"APIC GET error", "GET", `{"totalCount":"1","imdata":[{"error":{"attributes":{"code":"122","text":"fixture permission denied"}}}]}`, 200},
		{"HTTP error", "GET", `{"totalCount":"1","imdata":[{"error":{"attributes":{"code":"400","text":"fixture bad request"}}}]}`, 400},
		{"HTTP 400 empty collection", "GET", `{"totalCount":"0","imdata":[]}`, http.StatusBadRequest},
		{"HTTP 500 empty collection", "GET", `{"totalCount":"0","imdata":[]}`, http.StatusInternalServerError},
		{"malformed JSON", "GET", `not-json`, 200},
		{"missing collection", "GET", `{"totalCount":"0"}`, 200},
		{"null collection", "GET", `{"totalCount":"0","imdata":null}`, 200},
		{"wrong collection shape", "GET", `{"totalCount":"0","imdata":{}}`, 200},
		{"missing count", "GET", `{"imdata":[]}`, 200},
		{"APIC POST error", "POST", `{"totalCount":"1","imdata":[{"error":{"attributes":{"code":"122","text":"fixture permission denied"}}}]}`, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			c := bulkStaticPathFixtureClient(server.URL)
			_, diags := bulkStaticPathRequest(c, tc.method, "uni/tn-fixture/ap-fixture/epg-fixture", nil)
			if !diags.HasError() {
				t.Fatal("request failure must remain an error")
			}
			if requests != 1 {
				t.Fatalf("control did not reach fixture exactly once: %d", requests)
			}
		})
	}
}

func TestBulkStaticPathPOSTRetainsOriginalPayload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"totalCount":"0","imdata":[]}`) }))
	defer server.Close()
	c := bulkStaticPathFixtureClient(server.URL)
	body, err := container.ParseJSON([]byte(`{"fvAEPg":{"attributes":{"dn":"uni/tn-fixture/ap-fixture/epg-fixture"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	result, diags := bulkStaticPathRequest(c, "POST", "uni/tn-fixture/ap-fixture/epg-fixture", body)
	if diags.HasError() || result != body {
		t.Fatalf("POST contract changed: %v %v", result, diags)
	}
}

func TestBulkStaticPathPlanRecreatesRemovedBindings(t *testing.T) {
	restored := false
	posts := 0
	const epg = "uni/tn-fixture/ap-fixture/epg-fixture"
	const interfaceDN = "topology/pod-1/paths-101/pathep-[eth1/60]"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "POST" {
			posts++
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), interfaceDN) || !strings.Contains(string(body), "vlan-1000") {
				t.Errorf("repair payload missing desired binding: %s", body)
			}
			restored = true
			fmt.Fprint(w, `{"totalCount":"0","imdata":[]}`)
		} else if restored {
			fmt.Fprintf(w, `{"totalCount":"1","imdata":[{"fvRsPathAtt":{"attributes":{"tDn":%q,"encap":"vlan-1000","descr":"","mode":"regular","instrImedcy":"lazy","primaryEncap":"unknown"}}}]}`, interfaceDN)
		} else {
			fmt.Fprint(w, `{"totalCount":"0","imdata":[]}`)
		}
	}))
	defer server.Close()
	c := bulkStaticPathFixtureClient(server.URL)
	resource := resourceAciBulkStaticPath()
	desired := map[string]interface{}{"application_epg_dn": epg, "static_path": []interface{}{map[string]interface{}{"interface_dn": interfaceDN, "encap": "vlan-1000"}}}
	data := schema.TestResourceDataRaw(t, resource.Schema, desired)
	data.SetId(epg)
	if diags := resourceAciBulkStaticPathRead(context.Background(), data, c); diags.HasError() {
		t.Fatal(diags)
	}
	config := terraform.NewResourceConfigRaw(desired)
	diff, err := resource.Diff(context.Background(), data.State(), config, c)
	if err != nil {
		t.Fatal(err)
	}
	if diff == nil || diff.Empty() || diff.RequiresNew() {
		t.Fatalf("expected in-place repair diff, got %v", diff)
	}
	state, diags := resource.Apply(context.Background(), data.State(), diff, c)
	if diags.HasError() {
		t.Fatal(diags)
	}
	if posts != 1 || state.ID != epg || state.Attributes["static_path.#"] != "1" {
		t.Fatalf("unexpected repaired state/posts: %v %d", state, posts)
	}
	next, err := resource.Diff(context.Background(), state, config, c)
	if err != nil {
		t.Fatal(err)
	}
	if next != nil && !next.Empty() {
		t.Fatalf("repair is not converged: %v", next)
	}
}

func TestBulkStaticPathInconsistentCountKeepsSDKDiagnostics(t *testing.T) {
	const response = `{"totalCount":"0","imdata":[{"error":{"attributes":{"code":"122","text":"fixture inconsistent count"}}}]}`
	parsed, err := container.ParseJSON([]byte(response))
	if err != nil {
		t.Fatal(err)
	}
	sdkError := client.CheckForErrors(parsed, "GET", false)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, response) }))
	defer server.Close()
	result, diags := bulkStaticPathRequest(bulkStaticPathFixtureClient(server.URL), "GET", "uni/tn-fixture/ap-fixture/epg-fixture", nil)
	if diags.HasError() != (sdkError != nil) {
		t.Fatalf("SDK diagnostics changed: %v vs %v", diags, sdkError)
	}
	if result.String() != parsed.String() {
		t.Fatal("inconsistent response must remain available to its caller")
	}
}
