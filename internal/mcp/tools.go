// Error convention: fmt.Errorf("<verb> <noun>: %w", err) for wrapped errors; %v only for non-error interpolation.

package mcp

import (
	"github.com/mark3labs/mcp-go/mcp"
)

func flowTabIDArgs(description string) mcp.ToolOption {
	return func(tool *mcp.Tool) {
		mcp.WithString("id", mcp.Description(description+" Supply id or flow_id."))(tool)
		mcp.WithString("flow_id", mcp.Description("Alias for id. Supply one or the other; if both are set, they must match."))(tool)
	}
}

// registerTools wires every MCP tool to its handler.
//
// Each tool is registered through addReadTool or addWriteTool. That choice is
// the single classification point for read-only mode: a tool registered as a
// write tool is withheld when the server runs read-only, so the decision is
// made here, once, next to the tool's description — not at call time.
func (s *Server) registerTools() {
	// ---- list_flows ----------------------------------------------------
	listFlows := mcp.NewTool("list_flows",
		mcp.WithDescription(
			"Map the connected Node-RED instance: its flow tabs, subflows, how many "+
				"nodes each one owns, and which node types they contain. Use this as "+
				"the entry point when you don't know the layout of the runtime.\n\n"+
				"Returns a compact summary by default, without node bodies. To act on "+
				"specific nodes, follow up with search_flows (find nodes anywhere) or "+
				"get_flow (fetch one tab in full). Pass detail=\"full\" only when you "+
				"genuinely need every node of every tab at once — on a real instance "+
				"that response is very large.\n\n"+
				"### Working with large instances\n\n"+
				"When detail=\"full\" and the instance has more nodes than the configured "+
				"threshold (default 200), the tool returns a warning instead of the full "+
				"payload to protect the model context window. Pass force=true to override "+
				"the guard, or use get_flow to fetch one tab at a time.\n\n"+
				"Note: Node-RED redacts credential values in API responses; credential "+
				"fields are present but their values are always empty strings.",
		),
		mcp.WithString("detail",
			mcp.Description("\"summary\" (default) for the compact map, or \"full\" for the entire raw flow config."),
			mcp.Enum("summary", "full"),
		),
		mcp.WithBoolean("force",
			mcp.Description("Set to true to bypass the node-count safeguard when using detail=\"full\". Use with caution on large deployments.")),
	)
	s.addReadTool(listFlows, s.handleListFlows)

	// ---- search_flows --------------------------------------------------
	searchFlows := mcp.NewTool("search_flows",
		mcp.WithDescription(
			"Find nodes across every flow without downloading the whole configuration. "+
				"Filter by free text, by node type, or both.\n\n"+
				"The text query is matched case-insensitively against each node's full "+
				"JSON, so it finds values that live in node-specific fields: an MQTT "+
				"topic, an HTTP url, a node name, even a line inside a function body. "+
				"Each hit reports the node verbatim plus the tab it belongs to, which "+
				"is what you need to then call get_flow or update_flow. Read-only.",
		),
		mcp.WithString("query",
			mcp.Description("Free text to look for, e.g. \"home/temp\", \"api.example.com\", \"parseTemperature\".")),
		mcp.WithString("type",
			mcp.Description("Exact node type to filter by, e.g. \"mqtt in\", \"function\", \"http request\", \"mqtt-broker\".")),
		mcp.WithNumber("limit",
			mcp.Description("Maximum nodes to return (1-100, default 20). The response always reports the true total.")),
	)
	s.addReadTool(searchFlows, s.handleSearchFlows)

	// ---- get_flow ------------------------------------------------------
	getFlow := mcp.NewTool("get_flow",
		mcp.WithDescription(
			"Fetch a single Node-RED flow tab by its ID, returned as its full "+
				"JSON document (tab metadata plus every node it owns).\n\n"+
				"When the tab has more nodes than the configured limit (default 200), "+
				"the tool returns a warning instead, to protect the model context "+
				"window. Use search_flows to find specific nodes, or pass force=true "+
				"to get the whole tab.\n\n"+
				"Note: Node-RED redacts credential values in API responses; credential "+
				"fields are present but their values are always empty strings.",
		),
		flowTabIDArgs("The flow tab ID (as shown by list_flows)."),
		mcp.WithBoolean("force",
			mcp.Description("Set to true to get the tab even when it is above the node limit.")),
	)
	s.addReadTool(getFlow, s.handleGetFlow)

	// ---- create_flow ---------------------------------------------------
	createFlow := mcp.NewTool("create_flow",
		mcp.WithDescription(
			"Create a new Node-RED flow tab. Pass the full flow JSON document "+
				"(at minimum {\"label\":\"...\",\"nodes\":[...]}). Node-RED assigns "+
				"the ID and returns the created flow. A backup is taken first.\n\n"+
				"WARNING: this tool can deploy any node type the Node-RED instance has "+
				"installed, including exec/system nodes that execute shell commands on "+
				"the Node-RED host. The MCP server blocks a configurable set of node "+
				"types (MCP_NODE_DENYLIST, default: exec,system); see SECURITY.md.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		mcp.WithString("flow", mcp.Required(),
			mcp.Description("The flow document as a JSON string.")),
	)
	s.addWriteTool(createFlow, s.handleCreateFlow)

	// ---- export_flow / import_flow ------------------------------------
	// Editor clipboard model exposed as MCP tools. export_flow returns
	// the flat array the editor exports; import_flow takes that shape
	// back and creates a new flow tab on this instance (issue #337).
	exportFlow := mcp.NewTool("export_flow",
		mcp.WithDescription(
			"Read a flow tab in editor clipboard format: the same flat JSON array the "+
				"Node-RED editor exports — the tab as one element (\"type\":\"tab\"), then "+
				"each of its nodes, then the global config nodes and subflow definitions "+
				"they use. Use this to capture a tested flow, then call import_flow on "+
				"another instance (or paste it into the editor). Wires round-trip intact. "+
				"Read-only.",
		),
		flowTabIDArgs("The flow tab ID to export."),
	)
	s.addReadTool(exportFlow, s.handleExportFlow)

	importFlow := mcp.NewTool("import_flow",
		mcp.WithDescription(
			"Create a new flow tab from an editor clipboard JSON document: the flat "+
				"array export_flow returns or the Node-RED editor exports. Exactly one "+
				"element must be a tab — split multi-tab pastes by hand. Node ids are kept "+
				"unless one already exists on this instance; then every node id of the copy "+
				"is reminted and its wires and references rewritten. Global config nodes "+
				"and subflows the instance already has are reused; a subflow it lacks must "+
				"be created first with create_subflow. Returns the runtime-assigned id of "+
				"the new tab, and names each http in route (method + url) of the copy that "+
				"an existing node already serves, with that node and its tab.\n\n"+
				"WARNING: this tool can deploy any node type the Node-RED instance has "+
				"installed, including exec/system nodes that execute shell commands on "+
				"the Node-RED host. The MCP server blocks a configurable set of node "+
				"types (MCP_NODE_DENYLIST, default: exec,system); see SECURITY.md.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		mcp.WithString("clipboard", mcp.Required(),
			mcp.Description("Editor clipboard JSON: a flat array with one tab element plus its nodes and dependencies. Either the raw array or a JSON-encoded string is accepted.")),
	)
	s.addWriteTool(importFlow, s.handleImportFlow)

	// ---- update_flow ---------------------------------------------------
	updateFlow := mcp.NewTool("update_flow",
		mcp.WithDescription(
			"Replace an existing flow tab with a new JSON document (PUT semantics: "+
				"the whole flow is replaced). Read the flow first with get_flow, modify "+
				"it, and send it back intact — every node field is preserved.\n\n"+
				"WARNING: this tool can deploy any node type, including exec/system "+
				"nodes that execute shell commands on the Node-RED host. The MCP "+
				"server blocks a configurable set of node types (MCP_NODE_DENYLIST, "+
				"default: exec,system); see SECURITY.md.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		flowTabIDArgs("The flow tab ID to replace."),
		mcp.WithString("flow", mcp.Required(),
			mcp.Description("The complete new flow document as a JSON string.")),
		withDryRun(),
	)
	s.addWriteTool(updateFlow, s.handleUpdateFlow)

	// ---- add_node -------------------------------------------------------
	addNode := mcp.NewTool("add_node",
		mcp.WithDescription(
			"Append one node without replacing the rest of the tab. Prefer this over "+
				"rewriting the tab with update_flow, which drops omitted fields. Wires "+
				"and subflow port counts are validated before writing.\n\n"+
				"Supply an id and type. If another tab owns the id, the error names it; "+
				"choose a fresh id. Use connect_nodes if you add it without outgoing wires.\n\n"+
				"WARNING: this tool can deploy any node type, including exec/system "+
				"nodes that execute shell commands on the Node-RED host. The MCP "+
				"server blocks a configurable set of node types (MCP_NODE_DENYLIST, "+
				"default: exec,system); see SECURITY.md.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		mcp.WithString("flow_id", mcp.Required(),
			mcp.Description("The flow tab to add the node to (from list_flows or search_flows).")),
		mcp.WithObject("node", mcp.Required(),
			mcp.Description(`The node as a JSON object, e.g. {"id":"n7","type":"debug","z":"tabA","wires":[]}. A JSON-encoded string is also accepted.`),
			mcp.AdditionalProperties(true),
		),
		withDryRun(),
	)
	s.addWriteTool(addNode, s.handleAddNode)

	// ---- update_node ----------------------------------------------------
	updateNode := mcp.NewTool("update_node",
		mcp.WithDescription(
			"Replace only the properties supplied for one node. Wires reference its "+
				"id, so the id cannot change. To move between tabs, use delete_node + "+
				"add_node with the destination tab.\n\n"+
				"Patches with broken group, link, wire or flow references are rejected. "+
				"To remove an output that still has wires, clear them in the same patch.\n\n"+
				"WARNING: this tool can deploy any node type, including exec/system "+
				"nodes that execute shell commands on the Node-RED host. The MCP "+
				"server blocks a configurable set of node types (MCP_NODE_DENYLIST, "+
				"default: exec,system); the node is judged after your patch is "+
				"merged, so changing a node's type to a blocked one is refused; see "+
				"SECURITY.md.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		mcp.WithString("flow_id", mcp.Required(),
			mcp.Description("The flow tab that owns the node.")),
		mcp.WithString("node_id", mcp.Required(),
			mcp.Description("The node to change (from search_flows or get_flow).")),
		mcp.WithString("properties", mcp.Required(),
			mcp.Description(`A JSON object of properties to merge, e.g. {"topic":"home/new","qos":"2"}.`)),
		withDryRun(),
	)
	s.addWriteTool(updateNode, s.handleUpdateNode)

	// ---- delete_node ----------------------------------------------------
	deleteNode := mcp.NewTool("delete_node",
		mcp.WithDescription(
			"Remove one node from a flow tab, and every reference to it: wires, "+
				"link out links, group members, and the scope of catch, status and "+
				"complete nodes. Members of a deleted group move up to its parent group.\n\n"+
				"Cleaning up matters: Node-RED accepts references aimed at a node that no "+
				"longer exists and simply never delivers to them, leaving "+
				"a flow that looks intact and quietly does less than it should.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		mcp.WithString("flow_id", mcp.Required(),
			mcp.Description("The flow tab that owns the node.")),
		mcp.WithString("node_id", mcp.Required(),
			mcp.Description("The node to remove.")),
		withDryRun(),
	)
	s.addWriteTool(deleteNode, s.handleDeleteNode)

	// ---- connect_nodes --------------------------------------------------
	connectNodes := mcp.NewTool("connect_nodes",
		mcp.WithDescription(
			"Wire one node's output to another node's input.\n\n"+
				"Node-RED stores connections as an array of arrays indexed by output "+
				"port, which is easy to get wrong by hand — replacing a port instead of "+
				"adding to it silently drops existing connections. This appends to the "+
				"port you name, grows the array if that port does not exist yet (a switch "+
				"node's later outputs), and answers \"already connected\" without deploying "+
				"or taking a backup. The port is a whole number from 0 to 999. A port at or past the "+
				"source's output count (a function or trigger node's outputs, a switch "+
				"node's rules, a subflow instance's outputs) is refused: the runtime "+
				"would never send on it. So is a wire from a node without outputs "+
				"(debug, http "+
				"response, link out, mqtt out) or into one without inputs (inject, catch, "+
				"status, link in): it would never deliver.\n\n"+
				"Both nodes must be in the same tab.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		mcp.WithString("flow_id", mcp.Required(),
			mcp.Description("The flow tab holding both nodes.")),
		mcp.WithString("from_id", mcp.Required(),
			mcp.Description("The source node, whose output is being wired.")),
		mcp.WithString("to_id", mcp.Required(),
			mcp.Description("The target node, which will receive the messages.")),
		mcp.WithNumber("port",
			mcp.Description("Output port index on the source, a whole number from 0 to 999. Default 0, which is the only port most nodes have.")),
		withDryRun(),
	)
	s.addWriteTool(connectNodes, s.handleConnectNodes)

	// ---- delete_flow ---------------------------------------------------
	deleteFlow := mcp.NewTool("delete_flow",
		mcp.WithDescription(
			"Delete a flow tab and all its nodes.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		flowTabIDArgs("The flow tab ID to delete."),
		withDryRun(),
	)
	s.addWriteTool(deleteFlow, s.handleDeleteFlow)

	// ---- validate_flow -------------------------------------------------
	// validate_flow runs the same structural checks the write path applies
	// (dangling wires, duplicate / missing ids, missing x/y) against an
	// arbitrary flow document, WITHOUT writing it. The caller formats the
	// returned issues list so a model can see "would this break?" before
	// committing. Read-only: no HTTP, no state change.
	validateFlow := mcp.NewTool("validate_flow",
		mcp.WithDescription(
			"Run the structural checks the write path applies (dangling wires, "+
				"duplicate or missing ids, missing types, missing x/y canvas coordinates, and "+
				"JavaScript syntax in function-node func/initialize/finalize bodies) "+
				"against a flow document WITHOUT writing it. Optional mode=create ignores provisional "+
				"node z ownership in a tab document; mode=update checks z against id (or the "+
				"document's top-level id). If neither id is available, update mode refuses the "+
				"request. Without mode, today's checks apply. Mode does not affect flat "+
				"arrays (the GET /flows shape), which are always checked as a whole: ids must "+
				"be unique across every tab, subflow and config node, and every node and group must belong to a tab "+
				"or a subflow definition. Returns every issue found so the "+
				"caller can fix them all at once, rather than discover one per failed "+
				"deploy. Also reports advisory warnings for selected core nodes: output counts, "+
				"Change/Switch property types and HTTP In without a reachable HTTP Response. "+
				"Warnings do not change ok or block writes. Read-only — nothing is sent to the runtime.",
		),
		mcp.WithString("flow", mcp.Required(),
			mcp.Description("The flow document as a JSON string (same shape as create_flow).")),
		mcp.WithString("mode",
			mcp.Description("Optional tab-document context: create ignores provisional z ownership; update validates it against id, falling back to the document's top-level id. If neither is available, update mode refuses the request. Flat arrays are judged as today regardless of mode."),
			mcp.Enum("create", "update")),
		flowTabIDArgs("Tab id for mode=update; falls back to the document's top-level id."),
	)
	s.addReadTool(validateFlow, s.handleValidateFlow)

	// ---- disable_flow / enable_flow ------------------------------------
	// Flips the "disabled" flag on an existing flow tab via the same
	// editFlow read-modify-write path the granular node tools use. Goes
	// through snapshot + wire validation + writeMu, so concurrent edits
	// cannot race a disable against a node mutation. Both are write
	// tools: disabling a tab stops it from running, and Node-RED's editor
	// does not surface any undo.
	disableFlow := mcp.NewTool("disable_flow",
		mcp.WithDescription(
			"Stop a flow tab from running without deleting it. Flips the tab's "+
				"\"disabled\" flag via PUT /flow/:id. The tab stays in the editor "+
				"and can be re-enabled with enable_flow.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		flowTabIDArgs("The flow tab ID to disable (as shown by list_flows). It must be a single path segment: no /, \\, or %, and not . or .."),
		withDryRun(),
	)
	s.addWriteTool(disableFlow, s.handleDisableFlow)

	enableFlow := mcp.NewTool("enable_flow",
		mcp.WithDescription(
			"Re-enable a previously disabled flow tab. Flips the tab's "+
				"\"disabled\" flag back to false via PUT /flow/:id. The tab starts "+
				"running again with whatever nodes were already on it — no redeploy needed.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		flowTabIDArgs("The flow tab ID to enable (as shown by list_flows). It must be a single path segment: no /, \\, or %, and not . or .."),
		withDryRun(),
	)
	s.addWriteTool(enableFlow, s.handleEnableFlow)

	// ---- subflow CRUD --------------------------------------------------
	// Subflow definitions live in /flow/global (the admin API does not
	// expose them through /flow/:id). All six tools go through the same
	// nodered.Client helpers which handle the fetch-modify-PUT dance and
	// the wire/backup guards. The descriptions call this out so a
	// caller that wants to know why there is no direct endpoint does
	// not have to read the source.
	listSubflows := mcp.NewTool("list_subflows",
		mcp.WithDescription(
			"List every subflow definition currently installed in the "+
				"runtime, as opaque JSON.\n\n"+
				"Subflow definitions are not flow tabs: they live in a separate "+
				"collection on the runtime, are not addressable by /flow/:id, "+
				"and are not shown by list_flows (which only returns tabs and "+
				"their contents). Use this to discover what reusable subflows "+
				"the instance knows about, then follow up with get_subflow to "+
				"read one, or instantiate_subflow to drop an instance into a tab. "+
				"Read-only.",
		),
	)
	s.addReadTool(listSubflows, s.handleListSubflows)

	getSubflow := mcp.NewTool("get_subflow",
		mcp.WithDescription(
			"Fetch a single subflow definition by ID, returned as its full "+
				"JSON document (the subflow metadata, in/out port descriptors, "+
				"environment variables, and every node the subflow contains). "+
				"Read-only.",
		),
		mcp.WithString("id", mcp.Required(),
			mcp.Description("The subflow definition ID (as shown by list_subflows).")),
	)
	s.addReadTool(getSubflow, s.handleGetSubflow)

	createSubflow := mcp.NewTool("create_subflow",
		mcp.WithDescription(
			"Install a new subflow definition. The runtime's subflow collection "+
				"is replaced wholesale, so this tool reads the current set, "+
				"appends the new one, and writes the lot back.\n\n"+
				"Pass the full subflow JSON object: at minimum {\"id\":\"...\", "+
				"\"type\":\"subflow\", \"name\":\"...\"} with a nodes array "+
				"describing the internal logic. Fails with a clear error if a "+
				"subflow with the same id already exists; use update_subflow to "+
				"change an existing one.\n\n"+
				"The definition is validated with the same rules a tab is: a wire inside "+
				"the subflow that names a node which is not in it, and a node whose z "+
				"names anything but the subflow, are refused before the runtime is "+
				"contacted. A node without z gets the subflow id.\n\n"+
				"WARNING: this tool can deploy any node type, including exec/system "+
				"nodes that execute shell commands on the Node-RED host. The MCP "+
				"server blocks a configurable set of node types (MCP_NODE_DENYLIST, "+
				"default: exec,system), including inside the subflow's own nodes; see "+
				"SECURITY.md.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		mcp.WithString("subflow", mcp.Required(),
			mcp.Description("The subflow definition as a JSON object or JSON-encoded string.")),
		withDryRun(),
	)
	s.addWriteTool(createSubflow, s.handleCreateSubflow)

	updateSubflow := mcp.NewTool("update_subflow",
		mcp.WithDescription(
			"Replace an existing subflow definition. The runtime's subflow "+
				"collection is replaced wholesale, so this tool reads the "+
				"current set, swaps the named entry, and writes it back. "+
				"Fails with a 404-style error if it does not exist; use "+
				"create_subflow for new ones.\n\n"+
				"The definition is validated with the same rules a tab is: a wire that "+
				"names a node outside it, or a node whose z names anything but the "+
				"subflow, is refused before the runtime is contacted. A node without z "+
				"gets the subflow id. An update that leaves an "+
				"instance wired to an output the new definition lacks is refused with "+
				"the list of instances, unless prune_wires is set. With prune_wires the "+
				"tabs are pruned first; if the definition write then fails, repeating the "+
				"call finishes.\n\n"+
				"WARNING: this tool can deploy any node type, including exec/system "+
				"nodes that execute shell commands on the Node-RED host. The MCP "+
				"server blocks a configurable set of node types (MCP_NODE_DENYLIST, "+
				"default: exec,system), including inside the subflow's own nodes; see "+
				"SECURITY.md.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		mcp.WithString("id", mcp.Required(),
			mcp.Description("The subflow definition ID to replace.")),
		mcp.WithString("subflow", mcp.Required(),
			mcp.Description("The replacement subflow definition as a JSON object or JSON-encoded string. The id field must match the path id.")),
		mcp.WithBoolean("prune_wires",
			mcp.Description("Set to true to remove the wires that sit on outputs the new definition no longer has. Without it such an update is refused with the list of instances that would lose a wire, and nothing is written.")),
		withDryRun(),
	)
	s.addWriteTool(updateSubflow, s.handleUpdateSubflow)

	deleteSubflow := mcp.NewTool("delete_subflow",
		mcp.WithDescription(
			"Remove a subflow definition. Fails with a 404-style error if no subflow with "+
				"the given id exists.\n\n"+
				"A definition that is still in use is NOT deleted: when any instance node "+
				"of type \"subflow:<id>\" is left behind — in a flow tab or nested inside "+
				"another subflow definition — the runtime can no longer resolve that type "+
				"and the affected flows never deploy. The call fails with the list of "+
				"references to remove first; the definition is left untouched. Remove the "+
				"instances with delete_node (an instance in a flow tab) or by rewriting the "+
				"enclosing definition with update_subflow (an instance nested in another "+
				"subflow); this tool never removes them for you.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		mcp.WithString("id", mcp.Required(),
			mcp.Description("The subflow definition ID to remove.")),
		withDryRun(),
	)
	s.addWriteTool(deleteSubflow, s.handleDeleteSubflow)

	instantiateSubflow := mcp.NewTool("instantiate_subflow",
		mcp.WithDescription(
			"Add a new instance of a subflow to a flow tab.\n\n"+
				"The new node's type is set to \"subflow:<id>\" — the format the "+
				"runtime and the editor both expect — and its z (owning tab) is "+
				"set to flow_id. Other instance properties (name, x, y, wires, "+
				"env, custom keys) are taken from params verbatim, so callers can "+
				"pass overrides without the MCP knowing about them.\n\n"+
				"The wires are validated like any other node add, and may not have "+
				"more ports than the subflow has outputs. If flow_id does "+
				"not exist, or subflow_id is not a known definition, the call fails "+
				"before anything is written. Read /list_subflows first for subflow "+
				"ids, and /get_flow for tab ids.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		mcp.WithString("flow_id", mcp.Required(),
			mcp.Description("The flow tab to add the instance to (from list_flows or search_flows).")),
		mcp.WithString("subflow_id", mcp.Required(),
			mcp.Description("The subflow definition to instantiate (from list_subflows).")),
		mcp.WithObject("params",
			mcp.Description("Optional instance overrides, e.g. {\"id\":\"inst1\",\"name\":\"first\",\"x\":200,\"y\":100,\"wires\":[[\"n2\"]],\"env\":[{\"name\":\"foo\",\"value\":\"bar\"}]}. A JSON-encoded string is also accepted."),
			mcp.AdditionalProperties(true),
		),
		withDryRun(),
	)
	s.addWriteTool(instantiateSubflow, s.handleInstantiateSubflow)

	// ---- inject_node ---------------------------------------------------
	injectNode := mcp.NewTool("inject_node",
		mcp.WithDescription(
			"WARNING: executes the live Node-RED flow and may trigger real external "+
				"side effects (HTTP requests, MQTT publishes, database writes, email, etc.). "+
				"Do not use on production flows without operator confirmation.\n\n"+
				"Manually fire an inject node by its ID (POST /inject/:id), kicking "+
				"off a flow on demand without opening the editor.\n\n"+
				"By default the inject fires with whatever the node was configured "+
				"to send (its payload, topic, etc.). Pass `msg` to override the whole "+
				"message: the runtime forwards the body to node.receive when "+
				"it carries the magic __user_inject_props__ trigger, so an "+
				"empty array there means \"use this body as msg\" — perfect for "+
				"commissioning a flow with a specific input (\"what happens if "+
				"msg.payload = 'foo'?\"). The message is sent as a JSON object "+
				"or JSON-encoded string; anything json.Unmarshal accepts.\n\n"+
				"`payload` is deprecated: it is a shortcut for `msg.payload`, kept so "+
				"existing callers keep working. Pass `msg` instead — a `payload` on "+
				"its own only sets the message's payload, it does not replace the "+
				"whole message. When both are given, `msg` wins.",
		),
		mcp.WithString("id", mcp.Required(),
			mcp.Description("The ID of the inject node to trigger.")),
		mcp.WithObject("msg",
			mcp.Description("Optional. The whole message to send through the inject, as a JSON object or a JSON-encoded string: every field becomes a property of the message downstream (e.g. {\"topic\":\"a\",\"payload\":1}). Omit to fire the inject with its configured message."),
			mcp.AdditionalProperties(true),
		),
		mcp.WithObject("payload",
			mcp.Description("Deprecated: use msg instead. A shortcut for msg.payload — the value becomes the message's payload field. A JSON object (e.g. {\"foo\":1}) or a JSON-encoded string (e.g. \"42\" or \"[1,2,3]\"). Ignored when msg is given."),
			mcp.AdditionalProperties(true),
		),
	)
	s.addWriteTool(injectNode, s.handleInjectNode)

	// ---- list_nodes ----------------------------------------------------
	listNodes := mcp.NewTool("list_nodes",
		mcp.WithDescription(
			"List the node modules installed in the running Node-RED instance "+
				"(the palette), with their versions and enabled state.",
		),
	)
	s.addReadTool(listNodes, s.handleListNodes)

	// ---- get_node_info -------------------------------------------------
	getNodeInfo := mcp.NewTool("get_node_info",
		mcp.WithDescription(
			"Get metadata for a single installed node module by its npm package "+
				"name (e.g. \"node-red-node-mqtt\").",
		),
		mcp.WithString("module", mcp.Required(),
			mcp.Description("The node module name (as shown by list_nodes).")),
	)
	s.addReadTool(getNodeInfo, s.handleGetNodeInfo)

	// ---- install_node --------------------------------------------------
	installNode := mcp.NewTool("install_node",
		mcp.WithDescription(
			"Install a node module from npm into the running Node-RED instance "+
				"(adds it to the palette). MUTATES THE RUNTIME and can take a while "+
				"since npm runs under the hood. Returns the installed module info. "+
				"If the module is not found, use search_nodes to find the correct package name.",
		),
		mcp.WithString("module", mcp.Required(),
			mcp.Description("The npm package name, e.g. \"node-red-dashboard\".")),
		mcp.WithString("version",
			mcp.Description("Optional exact version to install. Latest if omitted.")),
	)
	s.addWriteTool(installNode, s.handleInstallNode)

	// ---- uninstall_node ------------------------------------------------
	uninstallNode := mcp.NewTool("uninstall_node",
		mcp.WithDescription(
			"Remove an installed node module from the palette (DELETE from the "+
				"runtime). MUTATES THE RUNTIME. Node-RED refuses to remove a module "+
				"whose nodes are still used by a flow; that error is returned as-is.",
		),
		mcp.WithString("module", mcp.Required(),
			mcp.Description("The module name to remove (as shown by list_nodes).")),
	)
	s.addWriteTool(uninstallNode, s.handleUninstallNode)

	// ---- enable_node ---------------------------------------------------
	enableNode := mcp.NewTool("enable_node",
		mcp.WithDescription(
			"Enable an installed node module (or a single node set within it). "+
				"MUTATES THE RUNTIME. The module stays installed either way; this "+
				"just flips its active state.",
		),
		mcp.WithString("module", mcp.Required(),
			mcp.Description("The module name to enable.")),
		mcp.WithString("set",
			mcp.Description("Optional node set within the module. Whole module if omitted.")),
	)
	s.addWriteTool(enableNode, s.handleEnableNode)

	// ---- disable_node --------------------------------------------------
	disableNode := mcp.NewTool("disable_node",
		mcp.WithDescription(
			"Disable an installed node module (or a single node set within it) "+
				"without uninstalling. MUTATES THE RUNTIME. Useful to debug a broken "+
				"palette by taking one module out of service.",
		),
		mcp.WithString("module", mcp.Required(),
			mcp.Description("The module name to disable.")),
		mcp.WithString("set",
			mcp.Description("Optional node set within the module. Whole module if omitted.")),
	)
	s.addWriteTool(disableNode, s.handleDisableNode)

	// ---- list_backups --------------------------------------------------
	listBackups := mcp.NewTool("list_backups",
		mcp.WithDescription(
			"List the flow-config backups saved before each write, newest first. "+
				"Every create/update/delete/restore takes one automatically.",
		),
	)
	s.addReadTool(listBackups, s.handleListBackups)

	// ---- diff_flows -----------------------------------------------------
	diffFlows := mcp.NewTool("diff_flows",
		mcp.WithDescription(
			"Compare two flow configurations and report what differs: which nodes were "+
				"added, removed, or changed, and which properties changed in each node.\n\n"+
				"Each property shows its value before and after; one that was added or "+
				"removed shows only the side that has it. A long value, such as a function "+
				"body, is marked \"excerpt\" and shows only the text around the first "+
				"difference, with its line; \"more\" means the change goes on after it. "+
				"\"movedOnly\" marks a node that only changed place or size on the canvas.\n\n"+
				"Since a backup is taken before every write, this answers \"what did that "+
				"last change actually do\" without reading two full configurations. Use "+
				"\"current\" for the live configuration and a backup name from list_backups "+
				"for a snapshot; \"latest\" resolves to the most recent backup.\n\n"+
				"Comparison is by node id and semantic, so a document whose keys were "+
				"reordered is not reported as a change. Runtime _users metadata on global "+
				"config nodes is ignored. Read-only.",
		),
		mcp.WithString("from", mcp.Required(),
			mcp.Description("Baseline: a backup filename, \"latest\", or \"current\".")),
		mcp.WithString("to",
			mcp.Description("What to compare against. Defaults to \"current\", the live configuration.")),
	)
	s.addReadTool(diffFlows, s.handleDiffFlows)

	// ---- restore_backup ------------------------------------------------
	restoreBackup := mcp.NewTool("restore_backup",
		mcp.WithDescription(
			"Restore the ENTIRE Node-RED flow config from a saved backup (a full "+
				"deployment that replaces everything). The current config is snapshotted "+
				"first for structural recovery only. Use list_backups to find "+
				"available snapshots; pass the backup filename or \"latest\" for the most recent.\n\n"+
				"A backup taken before the denylist changed can hold a now-blocked node "+
				"type; the restore is refused in that case (MCP_NODE_DENYLIST, default: "+
				"exec,system); see SECURITY.md.\n\n"+
				"The backup is also validated as the configuration it would install: a "+
				"backup whose references no longer resolve (a wire that points nowhere, "+
				"a node that belongs to no tab, an instance of a subflow whose definition "+
				"is missing) is refused before the runtime is contacted. Pass force=true "+
				"to install such a backup anyway — that is the recovery path for a "+
				"configuration that was valid on an older runtime. Function-node JavaScript "+
				"syntax is still checked and cannot be bypassed by force.\n\n"+backupRecoveryWarning,
		),
		mcp.WithString("backup", mcp.Required(),
			mcp.Description("Backup filename (from list_backups), or \"latest\".")),
		mcp.WithBoolean("force",
			mcp.Description("Set to true to restore the backup without validating its structural references. Function-node JavaScript syntax is still validated. Use it only for a backup that no longer validates and that you know is worth restoring.")),
		withDryRun(),
	)
	s.addWriteTool(restoreBackup, s.handleRestoreBackup)

	// ---- get_settings --------------------------------------------------
	getSettings := mcp.NewTool("get_settings",
		mcp.WithDescription(
			"Read the Node-RED server settings (adminAuth scheme, port, https, "+
				"editor theme, loaded plugins, ...). Useful for diagnosing connectivity "+
				"and configuration issues without opening the editor. Read-only.",
		),
	)
	s.addReadTool(getSettings, s.handleGetSettings)

	// ---- get_diagnostics -----------------------------------------------
	getDiagnostics := mcp.NewTool("get_diagnostics",
		mcp.WithDescription(
			"Read the Node-RED runtime diagnostics report: Node.js version and memory "+
				"usage, operating system, whether it runs in a container, locale and "+
				"timezone, and the effective settings. This is the fastest way to answer "+
				"\"what is this instance actually running on\" when diagnosing a problem. "+
				"Requires Node-RED 3.1 or later; older versions return a 404. Read-only.",
		),
	)
	s.addReadTool(getDiagnostics, s.handleGetDiagnostics)

	// ---- list_plugins ---------------------------------------------------
	listPlugins := mcp.NewTool("list_plugins",
		mcp.WithDescription(
			"List the editor plugins loaded by the runtime. Plugins extend the editor "+
				"rather than adding nodes, so they do not appear in list_nodes — this "+
				"completes the picture of what is installed. Read-only.",
		),
	)
	s.addReadTool(listPlugins, s.handleListPlugins)

	// ---- get_debug_messages ---------------------------------------------
	getDebugMessages := mcp.NewTool("get_debug_messages",
		mcp.WithDescription(
			"Read what the flows actually produced: the output of debug nodes, as it "+
				"appears in the editor's debug sidebar.\n\n"+
				"This closes the loop. After create_flow or update_flow, trigger the flow "+
				"with inject_node, then call this to see whether it did what you intended "+
				"and to read any errors it raised. Without it you can deploy a flow but "+
				"never observe it.\n\n"+
				"Collection starts with the server and runs continuously, so messages "+
				"produced before you asked are already captured. Pass since (an RFC 3339 "+
				"timestamp) to see only what arrived after a given moment — typically the "+
				"receivedAt of the last message you saw, or the time just before you "+
				"injected. The response reports the connection state and whether the "+
				"buffer overflowed, so silence is never ambiguous. Read-only.",
		),
		mcp.WithNumber("limit",
			mcp.Description("Maximum messages to return, newest last (1-200, default 50).")),
		mcp.WithString("since",
			mcp.Description("RFC 3339 timestamp, e.g. \"2026-07-27T08:15:00Z\". Only messages received after it are returned.")),
	)
	s.addReadTool(getDebugMessages, s.handleGetDebugMessages)

	// ---- get_context ----------------------------------------------------
	getContext := mcp.NewTool("get_context",
		mcp.WithDescription(
			"Read Node-RED context: the state flows keep between messages.\n\n"+
				"Context does not appear anywhere in the flow JSON, so a flow can look "+
				"completely correct and still misbehave because of a value it stored "+
				"earlier. Use this when a flow's logic reads right but its behaviour is "+
				"wrong.\n\n"+
				"Scope \"global\" is instance-wide. Scope \"flow\" needs the tab id, and "+
				"\"node\" needs the node id. Omit key to read all stores; a key reads from "+
				"the default store. Both return an array of {key, value, store} records "+
				"with decoded JSON values. No results are returned as []. Read-only: the "+
				"Node-RED admin API exposes no way to write context; use set_context for that.",
		),
		mcp.WithString("scope", mcp.Required(),
			mcp.Description("\"global\", \"flow\", or \"node\"."),
			mcp.Enum("global", "flow", "node"),
		),
		mcp.WithString("id",
			mcp.Description("Flow tab id or node id. Required for scope \"flow\" and \"node\", ignored for \"global\".")),
		mcp.WithString("key",
			mcp.Description("A single context key to read. Omit to return the whole store.")),
	)
	s.addReadTool(getContext, s.handleGetContext)

	// ---- set_context ----------------------------------------------------
	setContext := mcp.NewTool("set_context",
		mcp.WithDescription(
			"Write to the default Node-RED context store. Refused when the Node-RED version cannot be detected. "+
				"Scope global uses a temporary tab; scope flow requires the id of an enabled target tab "+
				"and installs two temporary nodes there. Node scope is read-only via get_context. "+
				"Only the temporary entries are deployed (nodes-only, never a tab restart). "+
				"The helper is removed after the write; an error reports any unconfirmed outcome or failed cleanup. "+
				"A backup is taken before the helper is installed. Avoid concurrent editor changes while this tool runs. "+backupRecoveryWarning,
		),
		mcp.WithString("scope", mcp.Required(),
			mcp.Description("Global or flow context."), mcp.Enum("global", "flow")),
		mcp.WithString("id", mcp.Description("Target tab id, required for flow scope; ignored for global.")),
		mcp.WithString("key", mcp.Required(),
			mcp.Description("The context key to set. Keys containing . or [ require path: true.")),
		mcp.WithBoolean("path", mcp.Description("Opt in to writing a dotted or bracketed context path.")),
		mcp.WithString("value", mcp.Required(), mcp.Description(`The value as a JSON-encoded string, e.g. "42", "\"hello\"", or "{\"a\":1}".`)),
	)
	s.addWriteTool(setContext, s.handleSetContext)

	// ---- get_flows_state ----------------------------------------------
	getFlowsState := mcp.NewTool("get_flows_state",
		mcp.WithDescription(
			// Node-RED 5.x GET /flows/state returns only {"state":"start"} or
			// {"state":"stop"} — no per-flow detail. Node-RED may add per-flow
			// state in a future version; update this description when that ships.
			"Read the current runtime state of Node-RED: whether the flows are "+
				"started or stopped. Node-RED 5.x returns only "+
				"{\"state\":\"start\"} or {\"state\":\"stop\"} — no per-flow detail. Read-only.",
		),
	)
	s.addReadTool(getFlowsState, s.handleGetFlowsState)

	// ---- get_runtime_logs --------------------------------------------
	getRuntimeLogs := mcp.NewTool("get_runtime_logs",
		mcp.WithDescription(
			"Read what the Node-RED runtime itself printed: boot messages, deploy "+
				"errors, module-load failures. The flow config can look correct and "+
				"still produce nothing, and the runtime log is the only place that "+
				"answers \"what did Node-RED think happened\" when a deploy fails "+
				"silently.\n\n"+
				"Filters: pass `level` (\"info\" | \"warn\" | \"error\") to drop the "+
				"noise, and pass `since` as either an RFC 3339 timestamp (e.g. "+
				"\"2026-07-28T19:00:00Z\") for everything after that moment, or as "+
				"a line offset \"-N\" for the last N lines. The default returns the "+
				"100 most recent lines, capped at 1000.\n\n"+
				"Caveat: stock Node-RED 5.x does not expose a `/logs` admin endpoint, "+
				"so a 404 here is the expected answer today. The tool surfaces that as "+
				"a clear operator hint, not a generic HTTP error. Read-only.",
		),
		mcp.WithString("since",
			mcp.Description("Either an RFC 3339 timestamp (e.g. \"2026-07-28T19:00:00Z\") for entries at or after that time, or \"-N\" for the last N lines.")),
		mcp.WithString("level",
			mcp.Description("Filter by level: \"info\", \"warn\", or \"error\". Default: all levels."),
			mcp.Enum("info", "warn", "error")),
		mcp.WithNumber("limit",
			mcp.Description("Maximum lines to return (1-1000, default 100).")),
	)
	s.addReadTool(getRuntimeLogs, s.handleGetRuntimeLogs)

	// ---- get_node_status ----------------------------------------------
	getNodeStatus := mcp.NewTool("get_node_status",
		mcp.WithDescription(
			"Read the current runtime status of a Node-RED node, the same status "+
				"shown by the coloured dot under each node in the editor: connected, "+
				"reconnecting, errored, or disconnected.\n\n"+
				"This closes the loop on \"is this node actually doing anything\": a "+
				"node can be in the flow config and even receive messages, and still "+
				"be errored (a broker that has gone away, a parse error, a timeout). "+
				"Pass `node_id` for one node, or `flow_id` for every node in a tab.\n\n"+
				"The response carries the most recent status and, for an errored node, "+
				"the last error text. The cache is fed by the /comms WebSocket, which "+
				"is opt-in via `MCP_DEBUG_STREAM=true` — when the flag is off, the tool "+
				"reports a clear \"stream unavailable\" message rather than returning "+
				"stale data. Read-only: querying does not trigger any runtime side "+
				"effect.",
		),
		mcp.WithString("node_id",
			mcp.Description("The node to look up. Mutually exclusive with flow_id.")),
		mcp.WithString("flow_id",
			mcp.Description("The flow tab whose nodes you want to enumerate. The tool resolves the flow's node ids and joins them with the status cache; group, comment and tab entries are left out, and nodes in the flow but never seen by the tail are reported as \"no status\".")),
	)
	s.addReadTool(getNodeStatus, s.handleGetNodeStatus)

	// ---- set_flows_state ----------------------------------------------
	setFlowsState := mcp.NewTool("set_flows_state",
		mcp.WithDescription(
			"Start or stop the Node-RED runtime (\"start\" or \"stop\"). MUTATES the "+
				"runtime: stopping pauses all flow execution, starting resumes it.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		mcp.WithString("state", mcp.Required(),
			mcp.Description("Either \"start\" or \"stop\".")),
	)
	s.addWriteTool(setFlowsState, s.handleSetFlowsState)

	// ---- set_flows -----------------------------------------------------
	// ponytail: full-deploy tool. Kept for parity with the admin API; in practice
	// prefer create_flow / update_flow / delete_flow which are scoped to one tab.
	setFlows := mcp.NewTool("set_flows",
		mcp.WithDescription(
			"Replace the ENTIRE Node-RED flow config with a supplied flow array "+
				"(full deployment). MUTATES the runtime: this is the most destructive "+
				"operation the admin API exposes. Prefer create_flow / update_flow "+
				"/ delete_flow for single-tab edits.\n\n"+
				"WARNING: this tool can deploy any node type, including exec/system "+
				"nodes that execute shell commands on the Node-RED host. The MCP "+
				"server blocks a configurable set of node types (MCP_NODE_DENYLIST, "+
				"default: exec,system); see SECURITY.md.\n\n"+
				"The configuration is validated before it is deployed: a wire that points "+
				"nowhere, a node whose z names no tab, two entries that share an id, and "+
				"an instance of a subflow whose definition is missing are all refused, "+
				"and nothing is sent to the runtime. Pass force=true to deploy a "+
				"configuration the guard refuses anyway — the rules are the repository's "+
				"and one of them (a wire that leaves the tab that owns it) is stricter "+
				"than the runtime, which does resolve such a wire across tabs. Function-node "+
				"JavaScript syntax is still checked and cannot be bypassed by force.\n\n"+
				"A backup of the current configuration is taken automatically before the "+
				"write; restore_backup recovers the flow structure only. "+backupRecoveryWarning,
		),
		mcp.WithString("flows", mcp.Required(),
			mcp.Description("A JSON array of flow objects (the same shape returned by list_flows).")),
		mcp.WithBoolean("force",
			mcp.Description("Set to true to deploy without validating structural references. Function-node JavaScript syntax is still validated. Use it only for a configuration that the guard refuses and that you know is worth deploying.")),
		withDryRun(),
	)
	s.addWriteTool(setFlows, s.handleSetFlows)

	// ---- search_nodes --------------------------------------------------
	searchNodes := mcp.NewTool("search_nodes",
		mcp.WithDescription(
			"Search the public npm registry for node-red-* modules (uses the same "+
				"endpoint as flows.nodered.org). Returns name, version, description and "+
				"link per hit. Use this before install_node when you don't know the exact "+
				"npm package name. Read-only. "+
				"Requires outbound network access to the public npm registry "+
				"(https://registry.npmjs.org).",
		),
		mcp.WithString("query", mcp.Required(),
			mcp.Description("Free-text search, e.g. \"dashboard\", \"mqtt\", \"modbus\".")),
		mcp.WithNumber("limit",
			mcp.Description("Maximum hits to return (1-50, default 10).")),
	)
	s.addReadTool(searchNodes, s.handleSearchNodes)

	// ---- get_runtime_info ---------------------------------------------
	// Companion to get_diagnostics: that tool returns Node-RED's own
	// runtime report (memory, OS, runtime state); this one answers
	// "what can this MCP actually do here?" by combining the
	// detected NR version, the runtime-state gate, and the debug
	// stream flag into a per-tool capability matrix. Read-only.
	runtimeInfo := mcp.NewTool("get_runtime_info",
		mcp.WithDescription(
			"Report the MCP server's view of the connected Node-RED "+
				"runtime: detected Node-RED version, the runtime-state "+
				"gate, the debug-stream setting, and a per-tool capability "+
				"matrix classifying each registered tool as ok, "+
				"version_too_low, endpoint_not_mounted, setting_disabled, "+
				"stream_disabled, stream_disconnected, stream_unavailable, "+
				"stream_unknown, or unknown.\n\n"+
				"The two /comms tools (get_node_status, get_debug_messages) "+
				"are classified from the MCP_DEBUG_STREAM opt-in plus what "+
				"the MCP observed of the WebSocket: an enabled flag alone is "+
				"never reported as ok.\n\n"+
				"This is the single tool to call when an LLM session starts "+
				"on an unfamiliar runtime: it tells the model which tools "+
				"will work and which will fail before the first call is made. "+
				"If Node-RED is unreachable or denies access, it returns an "+
				"error that says so instead of the matrix.\n\n"+
				"Companion to get_diagnostics (which returns Node-RED's own "+
				"report); this tool returns the MCP server's report. Read-only.",
		),
	)
	s.addReadTool(runtimeInfo, s.handleGetRuntimeInfo)
}
