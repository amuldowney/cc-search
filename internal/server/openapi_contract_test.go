package server

import (
	"encoding/json"
	"testing"
)

func TestOpenAPIRefreshAndSearchDefaults(t *testing.T) {
	var document struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Ref string `json:"$ref"`
			}
		}
		Components struct {
			Parameters map[string]struct{ Schema struct{ Default any } }
			Schemas    map[string]json.RawMessage
		}
	}
	if err := json.Unmarshal(openAPIDocument, &document); err != nil {
		t.Fatal(err)
	}
	if document.Components.Parameters["Limit"].Schema.Default != float64(20) {
		t.Fatal("documented search default must be20")
	}
	if _, ok := document.Paths["/v1/refresh"]["post"]; !ok {
		t.Fatal("missing synchronous refresh endpoint")
	}
	if _, ok := document.Components.Schemas["Freshness"]; !ok {
		t.Fatal("missing freshness schema")
	}
	for _, path := range []string{"/v1/search", "/v1/last", "/v1/read", "/v1/context", "/v1/commands", "/v1/sessions", "/v1/info"} {
		found := false
		for _, parameter := range document.Paths[path]["get"].Parameters {
			found = found || parameter.Ref == "#/components/parameters/Refresh"
		}
		if !found {
			t.Errorf("%s does not document refresh=true", path)
		}
	}
}

func TestOpenAPIProvenanceAndBranchContract(t *testing.T) {
	var document struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Ref string `json:"$ref"`
			}
		}
		Components struct {
			Schemas map[string]json.RawMessage `json:"schemas"`
		}
	}
	if err := json.Unmarshal(openAPIDocument, &document); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/search", "/v1/last", "/v1/read", "/v1/context"} {
		refs := map[string]bool{}
		for _, parameter := range document.Paths[path]["get"].Parameters {
			refs[parameter.Ref] = true
		}
		for _, name := range []string{"Provenance", "VerifySource"} {
			if !refs["#/components/parameters/"+name] {
				t.Errorf("%s missing %s parameter", path, name)
			}
		}
	}
	readRefs := map[string]bool{}
	for _, parameter := range document.Paths["/v1/read"]["get"].Parameters {
		readRefs[parameter.Ref] = true
	}
	if !readRefs["#/components/parameters/Branch"] {
		t.Fatal("/v1/read missing branch parameter")
	}
	if _, ok := document.Components.Schemas["Provenance"]; !ok {
		t.Fatal("missing Provenance schema")
	}
	if _, ok := document.Components.Schemas["Navigation"]; !ok {
		t.Fatal("missing Navigation schema")
	}
}

func TestOpenAPISourceScopeContract(t *testing.T) {
	var d struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Ref string `json:"$ref"`
			}
		}
	}
	if err := json.Unmarshal(openAPIDocument, &d); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/search", "/v1/context", "/v1/last", "/v1/commands"} {
		refs := map[string]bool{}
		for _, p := range d.Paths[path]["get"].Parameters {
			refs[p.Ref] = true
		}
		for _, name := range []string{"Platform", "ActivityID", "ActivityRole"} {
			if !refs["#/components/parameters/"+name] {
				t.Errorf("%s missing %s", path, name)
			}
		}
	}
}

func TestOpenAPIBoundedReadContract(t *testing.T) {
	var d struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Ref string `json:"$ref"`
			}
		}
		Components struct {
			Schemas map[string]struct{ Properties map[string]json.RawMessage }
		}
	}
	if err := json.Unmarshal(openAPIDocument, &d); err != nil {
		t.Fatal(err)
	}
	refs := map[string]bool{}
	for _, p := range d.Paths["/v1/read"]["get"].Parameters {
		refs[p.Ref] = true
	}
	for _, name := range []string{"ReadIDs", "PageSize", "Cursor", "Through", "ReadLimit", "SourceVersion"} {
		if !refs["#/components/parameters/"+name] {
			t.Errorf("read is missing parameter %s", name)
		}
	}
	for schema, props := range map[string][]string{"Message": {"bodyRange", "cursor", "restartCursor"}, "MessageResponse": {"page", "range", "omittedIds"}, "ContextResponse": {"omittedIds"}} {
		for _, p := range props {
			if d.Components.Schemas[schema].Properties[p] == nil {
				t.Errorf("%s missing %s", schema, p)
			}
		}
	}
	for _, name := range []string{"BodyRange", "ReadPage", "ReadRange"} {
		if _, ok := d.Components.Schemas[name]; !ok {
			t.Errorf("missing %s schema", name)
		}
	}
}

func TestOpenAPIRetrievalControls(t *testing.T) {
	var d struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Ref  string `json:"$ref"`
				Name string `json:"name"`
			}
		}
	}
	if err := json.Unmarshal(openAPIDocument, &d); err != nil {
		t.Fatal(err)
	}
	for path, names := range map[string][]string{
		"/v1/search":   {"CWD", "Hours", "PerSession", "ReduceNoise", "Since", "Until", "ExcludeID", "ExcludeRange", "Explain"},
		"/v1/context":  {"CWD", "Hours", "WindowHours", "WindowMessages", "PerSession", "ReduceNoise", "Since", "Until", "ExcludeID", "ExcludeRange", "Explain"},
		"/v1/commands": {"CWD", "Hours", "IncludeCurrent", "CommandMatch", "Since", "Until", "ExcludeID", "ExcludeRange"},
		"/v1/last":     {"CWD", "WindowHours", "limit", "Since", "Until", "ExcludeID", "ExcludeRange"},
	} {
		for _, name := range names {
			found := false
			for _, p := range d.Paths[path]["get"].Parameters {
				found = found || p.Ref == "#/components/parameters/"+name || p.Name == name
			}
			if !found {
				t.Errorf("%s missing %s", path, name)
			}
		}
	}
}

func TestOpenAPIExplainIsOptionalOnSearchAndContext(t *testing.T) {
	var document struct {
		Components struct {
			Schemas map[string]json.RawMessage `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(openAPIDocument, &document); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"MessageResponse", "ContextResponse"} {
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(document.Components.Schemas[name], &schema); err != nil {
			t.Fatal(err)
		}
		if _, ok := schema.Properties["explain"]; !ok {
			t.Errorf("%s missing optional explain diagnostics", name)
		}
	}
}
