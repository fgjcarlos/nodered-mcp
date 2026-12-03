package nodered

import (
	"encoding/json"
	"fmt"
)

// The runtime indexes a subflow instance's wires by the outputs of its
// definition, so a port past them can never fire (issue #473).
// validateInstancePorts is the guard the edit paths that carry an instance
// share (add_node, update_node, connect_nodes and instantiate_subflow); the
// whole-configuration walk applies the same rule through readInstanceWires
// (issue #477).
//
// flows is the flat configuration the edit was built on, which is where the
// definition is resolved. A configuration that does not carry it leaves the
// output count unknown, and an unknown count is not a refusal — the same
// policy declaredOutputs applies to a node type it cannot judge. A malformed
// wires value is refused either way.
func validateInstancePorts(node json.RawMessage, flows []json.RawMessage) error {
	inst, err := readInstanceWires(node)
	if err != nil || !inst.present {
		return err
	}
	if outputs, known := subflowDefinitionOutputs(inst.id, flows); known && inst.ports > outputs {
		return instanceWiresError(inst.id, outputs, inst.ports)
	}
	return nil
}

// instanceWires is the port list one entry declares. present is false for a
// node that is not an instance, and for an instance whose wires are absent or
// null: there is no port list to judge.
type instanceWires struct {
	id      string
	ports   int
	present bool
}

// readInstanceWires reads the port list of a subflow instance. A malformed
// wires value is refused with the wording the write paths have always used;
// on the whole-configuration walk it is the wire rules' to report instead.
func readInstanceWires(node json.RawMessage) (instanceWires, error) {
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(node, &decoded); err != nil {
		return instanceWires{}, nil
	}
	id, ok := subflowInstanceType(nodeType(decoded))
	if !ok {
		return instanceWires{}, nil
	}
	wires, present := decoded["wires"]
	if !present || jsonTypeOf(wires) == "null" {
		return instanceWires{id: id}, nil
	}
	var ports [][]json.RawMessage
	if err := json.Unmarshal(wires, &ports); err != nil {
		// The guard the deployment already applied, moved ahead of it: the
		// wording stays the one the write path has always produced.
		return instanceWires{id: id}, &FlowGuardError{Message: invalidWiresMessage(nodeID(decoded), wires)}
	}
	return instanceWires{id: id, ports: len(ports), present: true}, nil
}

// subflowDefinitionOutputs is the number of outputs of the definition an
// instance names, resolved from the flat configuration. known is false when
// the configuration does not carry that definition.
func subflowDefinitionOutputs(id string, flows []json.RawMessage) (int, bool) {
	for _, entry := range flows {
		var m map[string]json.RawMessage
		if json.Unmarshal(entry, &m) != nil {
			continue
		}
		if stringField(m, "type") == "subflow" && stringField(m, "id") == id {
			return subflowOutputCount(entry), true
		}
	}
	return 0, false
}

// instanceWiresError is the refusal for an instance wired past the outputs of
// its definition. Both the edit paths and InstantiateSubflow build it here so
// their wording cannot drift apart.
func instanceWiresError(subflowID string, outputs, ports int) error {
	return fmt.Errorf("subflow %q has %d output(s), but the instance wires %d port(s): wires must have at most %d port(s)", subflowID, outputs, ports, outputs)
}
