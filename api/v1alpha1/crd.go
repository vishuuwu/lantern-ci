package v1alpha1

import (
	"fmt"
	"reflect"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

const (
	crdPlural   = "repositories"
	crdSingular = "repository"
)

// enumValues lists the allowed values of string enum types so the schema
// rejects typos the same way Validate does.
var enumValues = map[reflect.Type][]any{
	reflect.TypeFor[ForkPolicy]():      {string(ForkPolicyDeny), string(ForkPolicyRequireApproval), string(ForkPolicyAllow)},
	reflect.TypeFor[CanaryMode]():      {string(CanaryPassive), string(CanaryDispatch), string(CanaryOff)},
	reflect.TypeFor[Phase]():           {string(PhasePending), string(PhaseBlocked), string(PhaseReady), string(PhaseDegraded), string(PhaseSuspended), string(PhaseDeleting)},
	reflect.TypeFor[ConditionStatus](): {string(ConditionTrue), string(ConditionFalse), string(ConditionUnknown)},
	reflect.TypeFor[Severity]():        {string(SeverityError), string(SeverityWarning), string(SeverityInfo)},
	reflect.TypeFor[NewJobsPolicy]():   {string(NewJobsAuto), string(NewJobsManual)},
}

// schemaOverrides adds constraints and server-side defaults (mirroring
// Default) that cannot be derived from the Go types, keyed by JSON path.
var schemaOverrides = map[string]map[string]any{
	"spec.github":            {"pattern": `^[A-Za-z0-9](?:[A-Za-z0-9]|-[A-Za-z0-9])*/[A-Za-z0-9._-]+$`},
	"spec.githubURL":         {"default": DefaultGitHubURL},
	"spec.credentialRef":     {"pattern": credentialRef.String(), "maxLength": maxCredentialRefLen},
	"spec.labels":            {"minItems": 1, "default": toAny(DefaultLabels())},
	"spec.runnerGroup":       {"default": DefaultRunnerGroup},
	"spec.profile":           {"default": DefaultProfile},
	"spec.maxConcurrentJobs": {"minimum": 0},
	"spec.forkPolicy":        {"default": string(DefaultForkPolicy)},
	"spec.cache.maxLeases":   {"minimum": 0},
	"spec.canary.mode":       {"default": string(DefaultCanaryMode)},
	"spec.cutover.variable":  {"default": DefaultCutoverVar},
	"spec.jobs.newJobs":      {"default": string(DefaultNewJobs)},
	"spec.jobs.run[]":        {"pattern": jobKeyPattern},
	"spec.jobs.known[]":      {"pattern": jobKeyPattern},
	"spec.warmPool.min":      {"minimum": 0, "default": 0},
	"spec.warmPool.ttl":      {"default": DefaultWarmPoolTTL},
}

// jobKeyPattern mirrors ValidJobKey.
const jobKeyPattern = `^[A-Za-z0-9._-]+\.ya?ml:[A-Za-z_][A-Za-z0-9_-]*$`

// CRD renders an apiextensions.k8s.io/v1 CustomResourceDefinition for
// Repository. The OpenAPI v3 schema is derived from the Go types by
// reflection so it cannot drift from them.
func CRD() []byte {
	root := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"apiVersion": map[string]any{"type": "string"},
			"kind":       map[string]any{"type": "string"},
			"metadata":   map[string]any{"type": "object"},
			"spec":       schemaFor(reflect.TypeFor[RepositorySpec](), "spec"),
			"status":     schemaFor(reflect.TypeFor[RepositoryStatus](), "status"),
		},
		"required": []any{"spec"},
	}
	crd := map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": crdPlural + "." + Group},
		"spec": map[string]any{
			"group": Group,
			"scope": "Cluster",
			"names": map[string]any{
				"kind":       KindRepo,
				"listKind":   KindRepo + "List",
				"plural":     crdPlural,
				"singular":   crdSingular,
				"shortNames": []any{"repo"},
			},
			"versions": []any{map[string]any{
				"name":         Version,
				"served":       true,
				"storage":      true,
				"subresources": map[string]any{"status": map[string]any{}},
				"schema":       map[string]any{"openAPIV3Schema": root},
				"additionalPrinterColumns": []any{
					printerColumn("GitHub", "string", ".spec.github"),
					printerColumn("Phase", "string", ".status.phase"),
					printerColumn("Running", "integer", ".status.runningJobs"),
					printerColumn("Ready", "string", `.status.conditions[?(@.type=="Ready")].status`),
					printerColumn("Age", "date", ".metadata.creationTimestamp"),
				},
			}},
		},
	}
	out, err := yaml.Marshal(crd)
	if err != nil {
		// The input is a static tree of maps, slices and scalars.
		panic(fmt.Sprintf("v1alpha1: marshal CRD: %v", err))
	}
	return out
}

func printerColumn(name, typ, path string) map[string]any {
	return map[string]any{"name": name, "type": typ, "jsonPath": path}
}

var timeType = reflect.TypeFor[time.Time]()

func schemaFor(t reflect.Type, path string) map[string]any {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	var s map[string]any
	switch {
	case t == timeType:
		s = map[string]any{"type": "string", "format": "date-time"}
	case t.Kind() == reflect.String:
		s = map[string]any{"type": "string"}
		if enum, ok := enumValues[t]; ok {
			s["enum"] = enum
		}
	case t.Kind() == reflect.Bool:
		s = map[string]any{"type": "boolean"}
	case t.Kind() >= reflect.Int && t.Kind() <= reflect.Uint64:
		s = map[string]any{"type": "integer"}
		if t.Size() == 8 {
			s["format"] = "int64"
		}
	case t.Kind() == reflect.Float32 || t.Kind() == reflect.Float64:
		s = map[string]any{"type": "number"}
	case t.Kind() == reflect.Slice:
		s = map[string]any{"type": "array", "items": schemaFor(t.Elem(), path+"[]")}
	case t.Kind() == reflect.Map:
		s = map[string]any{"type": "object", "additionalProperties": schemaFor(t.Elem(), path+"{}")}
	case t.Kind() == reflect.Struct:
		s = structSchema(t, path)
	default:
		panic(fmt.Sprintf("v1alpha1: no schema mapping for %s at %s", t, path))
	}
	for k, v := range schemaOverrides[path] {
		s[k] = v
	}
	return s
}

func structSchema(t reflect.Type, path string) map[string]any {
	props := map[string]any{}
	var required []any
	for f := range t.Fields() {
		if !f.IsExported() {
			continue
		}
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		props[name] = schemaFor(f.Type, path+"."+name)
		if !strings.Contains(opts, "omitempty") {
			required = append(required, name)
		}
	}
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}
