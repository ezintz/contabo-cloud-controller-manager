package api

import (
	"fmt"
	"sync"

	"go.yaml.in/yaml/v3"
)

// A correction is one place where Contabo's real answers were seen to differ
// from its description. They were found by the sibling project
// github.com/ezintz/terraform-provider-contabo, which read a real account; this
// is the part of its list that concerns the operations used here.
//
// They are kept apart from the description, which stays exactly as Contabo
// publishes it, so that a new download can be compared with the old one and
// the corrections still apply to it.
type correction struct {
	schema, field string
	fix           func(schema, property *yaml.Node, field string) error
}

var corrections = []correction{
	// A server nobody has cancelled has null as its cancel date. The
	// description demands a date and also the pattern "yyyy-mm-dd", which as
	// a regular expression matches only those letters, so that no date could
	// meet it.
	{"InstanceResponse", "cancelDate", nullable},
	{"InstanceResponse", "cancelDate", without("pattern")},
	{"ListInstancesResponseData", "cancelDate", nullable},
	{"ListInstancesResponseData", "cancelDate", without("pattern")},

	// A server installed from a custom image has no
	// application and no list of SSH keys.
	{"InstanceResponse", "applicationId", nullable},
	{"InstanceResponse", "sshKeys", optional},
	{"ListInstancesResponseData", "applicationId", nullable},
	{"ListInstancesResponseData", "sshKeys", optional},

	// Where nothing went wrong with a server on a firewall, the error message is
	// null, and so is the name of a rule that was made without one.
	{"InstanceStatusRepresentation", "errorMessage", nullable},
	{"FirewallRuleResponse", "displayName", nullable},
}

// keepGoType stops the client generator from turning a corrected field into a
// pointer. Reading null or nothing into a plain Go value leaves it at its zero
// value, which is what the client wants, and the Go types stay as they were.
const keepGoType = "x-go-type-skip-optional-pointer"

func nullable(schema, property *yaml.Node, field string) error {
	set(property, "nullable", "true", "!!bool")
	// A field that may be missing is a pointer already and stays one.
	if required := value(schema, "required"); required != nil {
		for _, name := range required.Content {
			if name.Value == field {
				set(property, keepGoType, "true", "!!bool")
			}
		}
	}
	return nil
}

func optional(schema, property *yaml.Node, field string) error {
	required := value(schema, "required")
	if required == nil {
		return fmt.Errorf("is not required")
	}
	for i, name := range required.Content {
		if name.Value == field {
			required.Content = append(required.Content[:i], required.Content[i+1:]...)
			set(property, keepGoType, "true", "!!bool")
			return nil
		}
	}
	return fmt.Errorf("is not required")
}

func without(rule string) func(_, property *yaml.Node, _ string) error {
	return func(_, property *yaml.Node, _ string) error {
		if !remove(property, rule) {
			return fmt.Errorf("has no %s", rule)
		}
		return nil
	}
}

func value(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func set(mapping *yaml.Node, key, to, tag string) {
	if existing := value(mapping, key); existing != nil {
		*existing = yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: to}
		return
	}
	mapping.Content = append(mapping.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: to})
}

func remove(mapping *yaml.Node, key string) bool {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content = append(mapping.Content[:i], mapping.Content[i+2:]...)
			return true
		}
	}
	return false
}

// Corrected returns Contabo's description as its API really answers: the
// stored description with every correction applied. The client is generated
// from this, and the tests check requests and answers against it.
//
// A correction that no longer applies is an error, so that one Contabo has
// fixed in a newer description is noticed and deleted.
var Corrected = sync.OnceValues(func() ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(Description, &doc); err != nil {
		return nil, err
	}
	schemas := doc.Content[0]
	for _, key := range []string{"components", "schemas"} {
		if schemas = value(schemas, key); schemas == nil {
			return nil, fmt.Errorf("the description has no %s", key)
		}
	}
	for _, c := range corrections {
		name := c.schema + "." + c.field
		schema := value(schemas, c.schema)
		if schema == nil {
			return nil, fmt.Errorf("correction of %s: the description has no such schema", name)
		}
		properties := value(schema, "properties")
		if properties == nil || value(properties, c.field) == nil {
			return nil, fmt.Errorf("correction of %s: the schema has no such field", name)
		}
		if err := c.fix(schema, value(properties, c.field), c.field); err != nil {
			return nil, fmt.Errorf("correction of %s: the field %w", name, err)
		}
	}
	return yaml.Marshal(&doc)
})
