# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# CDC operations policy: the decision point for the mutating tools of the cdc-ops programs. Maestro builds
# the input from facts it holds (the run's parameters, the approval it recorded, its clock) and evaluates
# it in-process (OPA as a library; the policy is compiled into Maestro, see ../engine.go) after the human
# approval, immediately before the tool runs. A call of a marked tool that did not wait for a person reaches
# the policy with no approval in its input, and rule 1 refuses it. A non-empty deny_reason
# set is a refusal; an engine or data error is a refusal too (Maestro fails closed), and so is a key a
# rule needs that the data or the facts do not carry: a missing repair_armed is "not armed", a missing
# production is "production", a missing raw schema or refresh fact denies.
#
# Two kinds of rule live here. Configuration gates (which tenant may run which tool on which environment,
# approver groups, business hours, repair armed, the DDL allowlist) are decided from data.cdc. State gates
# (a stopped-run record before a repair, a lost or unattended slot before a drop) are enforced by the
# lakehouse module itself, inside the functions the tools call, on the live state at call time. The
# policy input carries no live pipeline state, only the facts the program read just before the run and
# passed as the tool's params: rules 3 and 4 below are the configuration half, rules 3b, 4b, 4c, 4d and 9
# check those facts (a missing fact denies where a rule needs it), and the module's own check is the one
# that binds.
package maestro.cdc

import rego.v1

default allow := false

allow if count(deny_reason) == 0

tenant := object.get(data.cdc.tenants, input.tenant, null)

env_name := input.params.env

env := object.get(data.cdc.envs, env_name, null)

# An environment entry that does not say whether it is production is treated as production, so the
# stricter rules apply to it: a missing key must never read as "not production".
production_env if {
	env != null
	object.get(env, "production", true) != false
}

# Rule 8: the test rig allows everything the module itself allows; the approval binding still holds.
env_gate_exempt if {
	env != null
	env.allow_all == true
}

approvers := a if {
	env != null
	a := object.get(env, "approvers", tenant.approvers)
} else := tenant.approvers

# --- policy data (missing data refuses: an undefined document must not read as "nothing forbids") --

deny_reason contains "policy data missing: data.cdc.tenants" if not data.cdc.tenants

deny_reason contains "policy data missing: data.cdc.envs" if not data.cdc.envs

deny_reason contains "policy data missing: data.cdc.ddl_allowlist" if {
	input.tool == "ensure_raw_table"
	not data.cdc.ddl_allowlist
}

# --- required facts (missing facts refuse) -------------------------------------------------------

deny_reason contains "required field missing: tool" if not input.tool

deny_reason contains "required field missing: env" if not input.params.env

deny_reason contains "tenant not enrolled in cdc-ops" if tenant == null

deny_reason contains "tool is not a reviewed cdc operation" if {
	tenant != null
	not input.tool in tenant.tools
}

deny_reason contains "environment is unknown" if {
	input.params.env
	env == null
}

# Rule 7: a write goes only to an environment in the tenant's list.
deny_reason contains "environment is not in the tenant's list" if {
	tenant != null
	env != null
	not env_name in tenant.envs
}

# --- Rule 1: the approval binds the code hash and has not expired ---------------------------------

deny_reason contains "no approval" if not input.approval

deny_reason contains "required field missing: code_hash" if not input.code_hash

deny_reason contains "required field missing: code_hash" if {
	input.code_hash
	not well_formed_hash(input.code_hash)
}

deny_reason contains "approval code hash missing" if {
	input.approval
	not input.approval.code_hash
}

deny_reason contains "approval does not match this code" if {
	input.approval
	input.approval.code_hash != input.code_hash
}

deny_reason contains "approval has no expiry" if {
	input.approval
	not input.approval.expires_at
}

deny_reason contains "required field missing: now" if {
	input.approval.expires_at
	not input.now
}

deny_reason contains "approval expiry unreadable" if {
	input.approval.expires_at
	not well_formed_time(input.approval.expires_at)
}

deny_reason contains "current time unreadable" if {
	input.approval.expires_at
	input.now
	not well_formed_time(input.now)
}

deny_reason contains "approval expired" if {
	input.approval.expires_at
	time.parse_rfc3339_ns(input.approval.expires_at) < time.parse_rfc3339_ns(input.now)
}

deny_reason contains "approver not permitted" if {
	input.approval
	tenant != null
	not input.approval.approver in approvers
}

well_formed_hash(h) if {
	is_string(h)
	h != ""
}

well_formed_time(t) if {
	is_string(t)
	is_number(time.parse_rfc3339_ns(t))
}

# --- Rule 2: a fresh bootstrap on a production environment ----------------------------------------

deny_reason contains "start_bootstrap on a production environment needs an approver from the environment's group" if {
	input.tool == "start_bootstrap"
	production_env
	not env_gate_exempt
	not input.approval.approver in object.get(env, "approvers", [])
}

deny_reason contains "start_bootstrap on a production environment is outside business hours" if {
	input.tool == "start_bootstrap"
	production_env
	not env_gate_exempt
	not within_business_hours
}

within_business_hours if {
	bh := env.business_hours
	ns := time.parse_rfc3339_ns(input.now)
	clock := time.clock([ns, bh.tz])
	clock[0] >= bh.start
	clock[0] < bh.end
	wd := time.weekday([ns, bh.tz])
	wd != "Saturday"
	wd != "Sunday"
}

# --- Rule 3: a repair only where the repair path is armed (the stopped-run record is checked by the module)

deny_reason contains "repair is not armed on this environment" if {
	input.tool == "start_repair"
	env != null
	not env_gate_exempt
	object.get(env, "repair_armed", false) != true
}

# Rule 3b (state half, from the facts the program read just before the run and passed as tool params; the
# module re-checks the live record at call time): a repair needs something repairable in those facts.

deny_reason contains "start_repair without a repairable record in the facts (stopped_run_present or repair_pending)" if {
	input.tool == "start_repair"
	not repairable_fact
}

repairable_fact if input.params.stopped_run_present == true

repairable_fact if input.params.repair_pending == true

# --- Rule 4: a slot drop on a production environment needs the environment's approver group ---------
# (drop_slot_remnant drops only a lost or unattended slot, which the module checks itself; stop_pipeline
# tears the run down and drops its slot in any state. No business-hours limit: a dead slot retains WAL
# on the source until it is dropped.)

slot_drop_tools := {"drop_slot_remnant", "stop_pipeline"}

deny_reason contains sprintf("%s on a production environment needs an approver from the environment's group", [input.tool]) if {
	input.tool in slot_drop_tools
	production_env
	not env_gate_exempt
	not input.approval.approver in object.get(env, "approvers", [])
}

# Rule 4b (state half, same facts): the facts must show a slot whose WAL is lost or that no manager
# attends; missing facts deny (undefined is not false). The module's check at call time is stricter: a
# slot a walsender holds, a running stager, or a workflow state it cannot read each refuse the drop.

deny_reason contains "drop_slot_remnant needs a lost or unattended slot in the facts (wal_status lost, or manager_running false)" if {
	input.tool == "drop_slot_remnant"
	not remnant_fact
}

remnant_fact if input.params.wal_status == "lost"

remnant_fact if input.params.manager_running == false

# Rule 4c (state half, same facts): neither tool on a run that can continue. run_can_continue is the
# program's reading just before the run: no manager, a manifest that is not a pending repair, its slot
# present with its WAL not lost, and a complete seed or a consistent point. Such a run is resumed; a
# teardown or a slot drop would turn it into a full re-seed and reset the raw history. A missing fact does
# not deny here (rule 4b and the module's checks still apply).

deny_reason contains sprintf("%s on a run that can continue (run_can_continue in the facts): resume it instead", [input.tool]) if {
	input.tool in slot_drop_tools
	input.params.run_can_continue == true
}

# Rule 4d (state half, same facts, fail closed: missing facts deny): a teardown only of a run no manager
# attends, or of one whose stream the module reports blocked by a source TRUNCATE. Row changes cannot
# carry a TRUNCATE, so the stager fails closed on it on every attempt and no retry, resume or repair
# passes it; the re-seed after the teardown reads the truncated state. A pipeline whose manager runs is
# otherwise live: a person stops it, a recovery does not.

deny_reason contains "stop_pipeline needs no running manager in the facts (manager_running false), or a stream blocked by a source TRUNCATE (stream_blocked)" if {
	input.tool == "stop_pipeline"
	not teardown_fact
}

teardown_fact if input.params.manager_running == false

teardown_fact if input.params.stream_blocked == "source_truncate"

# --- Rule 5: DDL only on the environment's own raw schema and only from the allowlist --------------

deny_reason contains "ensure_raw_table targets a schema that is not the environment's raw schema" if {
	input.tool == "ensure_raw_table"
	env != null
	input.params.schema != env.schema
}

deny_reason contains "the environment has no raw schema in the policy data" if {
	input.tool == "ensure_raw_table"
	env != null
	not env.schema
}

deny_reason contains "required field missing: schema" if {
	input.tool == "ensure_raw_table"
	not input.params.schema
}

deny_reason contains "ensure_raw_table operation is not in the DDL allowlist" if {
	input.tool == "ensure_raw_table"
	some op in object.get(input.params, "operations", [])
	not op in data.cdc.ddl_allowlist
}

deny_reason contains "required field missing: operations" if {
	input.tool == "ensure_raw_table"
	count(object.get(input.params, "operations", [])) == 0
}

# --- Rule 6: a pod restart only after a confirmed credential refresh and never during a repair begin step

deny_reason contains "restart_pods needs a confirmed credential refresh newer than the pod" if {
	input.tool == "restart_pods"
	not env_gate_exempt
	object.get(input.params, "secret_refresh_confirmed", false) != true
}

deny_reason contains "restart_pods is not allowed while a repair begin step runs" if {
	input.tool == "restart_pods"
	input.params.repair_begin_running == true
}

# --- Rule 9: a resume only on a run that can continue ---------------------------------------------
# (state half, same facts, fail closed: a missing fact denies. The module's check at call time binds: it
# reads the manifest and the slot immediately before the start and refuses every state in which a start
# would do anything but continue the run. No production gate beyond rule 1: a resume truncates nothing
# and drops nothing.)

deny_reason contains "resume_pipeline needs a run that can continue in the facts (run_can_continue)" if {
	input.tool == "resume_pipeline"
	object.get(input.params, "run_can_continue", false) != true
}

decision := {
	"allow": allow,
	"deny_reasons": sort(deny_reason),
}
