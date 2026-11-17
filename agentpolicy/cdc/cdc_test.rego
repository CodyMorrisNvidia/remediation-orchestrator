# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

package maestro.cdc_test

import rego.v1

import data.maestro.cdc

cdc_data := {
	"tenants": {"cdc-ops": {
		"tools": ["prepare_source", "start_repair", "start_bootstrap", "resume_pipeline", "stop_pipeline", "drop_slot_remnant", "ensure_raw_table", "restart_pods"],
		"envs": ["test-rig", "uat-a", "prod-a"],
		"approvers": ["jdoe"],
	}},
	"envs": {
		"test-rig": {"catalog": "cat-dev", "schema": "rig_schema", "production": false, "kind": "test-rig", "repair_armed": true, "allow_all": true, "approvers": ["jdoe"]},
		"uat-a": {"catalog": "cat-dev", "schema": "uat_schema", "production": false, "kind": "cnpg", "repair_armed": false, "approvers": ["jdoe"], "business_hours": {"tz": "UTC", "start": 8, "end": 18}},
		"prod-a": {"catalog": "cat-prod", "schema": "prod_schema", "production": true, "kind": "cnpg", "repair_armed": true, "approvers": ["oncall"], "business_hours": {"tz": "UTC", "start": 8, "end": 18}},
		"other": {"catalog": "cat-x", "schema": "x", "production": false, "kind": "cnpg", "repair_armed": true, "approvers": ["jdoe"]},
	},
	"ddl_allowlist": ["create_table_if_not_exists", "add_columns"],
}

good := {
	"tenant": "cdc-ops",
	"agent_label": "cdc_recovery",
	"tool": "start_repair",
	"code": "start_repair()",
	"code_hash": "sha256:abc",
	"params": {"env": "test-rig", "schema": "rig_schema", "operations": ["create_table_if_not_exists", "add_columns"], "stopped_run_present": true, "repair_pending": false, "wal_status": "reserved", "manager_running": false},
	"approval": {"approver": "jdoe", "approved_at": "2026-10-28T10:00:00Z", "code_hash": "sha256:abc", "expires_at": "2026-10-28T10:30:00Z"},
	"now": "2026-10-28T10:10:00Z",
	"started_by": "operator",
}

with_tool(tool) := object.union(good, {"tool": tool, "code": concat("", [tool, "()"])})

with_env(obj, env) := object.union(obj, {"params": object.union(obj.params, {"env": env})})

test_allow_repair_on_rig if {
	cdc.allow with input as good with data.cdc as cdc_data
}

test_allow_every_rig_tool if {
	every tool in ["prepare_source", "start_repair", "start_bootstrap", "stop_pipeline", "drop_slot_remnant", "ensure_raw_table"] {
		cdc.allow with input as with_tool(tool) with data.cdc as cdc_data
	}
}

test_deny_unknown_tenant if {
	bad := object.union(good, {"tenant": "someone"})
	not cdc.allow with input as bad with data.cdc as cdc_data
	"tenant not enrolled in cdc-ops" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_env_not_in_tenant_list if {
	bad := with_env(good, "other")
	not cdc.allow with input as bad with data.cdc as cdc_data
	"environment is not in the tenant's list" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_unknown_env if {
	bad := with_env(good, "nowhere")
	"environment is unknown" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_missing_env if {
	bad := json.remove(good, ["/params/env"])
	"required field missing: env" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_hash_mismatch_even_on_rig if {
	bad := json.patch(good, [{"op": "replace", "path": "/approval/code_hash", "value": "sha256:other"}])
	not cdc.allow with input as bad with data.cdc as cdc_data
	"approval does not match this code" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_expired_even_on_rig if {
	bad := json.patch(good, [{"op": "replace", "path": "/now", "value": "2026-10-28T11:00:00Z"}])
	"approval expired" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_no_approval if {
	bad := json.remove(good, ["/approval"])
	not cdc.allow with input as bad with data.cdc as cdc_data
	"no approval" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_missing_code_hash if {
	bad := json.remove(good, ["/code_hash"])
	not cdc.allow with input as bad with data.cdc as cdc_data
}

test_deny_approver_not_permitted if {
	bad := json.patch(good, [{"op": "replace", "path": "/approval/approver", "value": "mallory"}])
	"approver not permitted" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_repair_not_armed if {
	bad := with_env(good, "uat-a")
	not cdc.allow with input as bad with data.cdc as cdc_data
	"repair is not armed on this environment" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_allow_prepare_source_on_uat if {
	cdc.allow with input as with_env(with_tool("prepare_source"), "uat-a") with data.cdc as cdc_data
}

test_deny_bootstrap_prod_wrong_group if {
	bad := with_env(with_tool("start_bootstrap"), "prod-a")
	not cdc.allow with input as bad with data.cdc as cdc_data
	"start_bootstrap on a production environment needs an approver from the environment's group" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

prod_bootstrap := json.patch(with_env(with_tool("start_bootstrap"), "prod-a"), [{"op": "replace", "path": "/approval/approver", "value": "oncall"}])

test_allow_bootstrap_prod_in_hours if {
	cdc.allow with input as prod_bootstrap with data.cdc as cdc_data
}

test_deny_bootstrap_prod_outside_hours if {
	bad := json.patch(prod_bootstrap, [{"op": "replace", "path": "/now", "value": "2026-10-28T03:00:00Z"}, {"op": "replace", "path": "/approval/expires_at", "value": "2026-10-28T03:30:00Z"}])
	"start_bootstrap on a production environment is outside business hours" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_bootstrap_prod_weekend if {
	bad := json.patch(prod_bootstrap, [{"op": "replace", "path": "/now", "value": "2026-10-31T10:10:00Z"}, {"op": "replace", "path": "/approval/expires_at", "value": "2026-10-31T10:30:00Z"}])
	"start_bootstrap on a production environment is outside business hours" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

# --- rule 4: a slot drop on production needs the environment's approver group, at any hour ----------

prod_drop := json.patch(with_facts(with_env(with_tool("drop_slot_remnant"), "prod-a"), {"wal_status": "lost", "manager_running": false}), [{"op": "replace", "path": "/approval/approver", "value": "oncall"}])

prod_stop := json.patch(with_env(with_tool("stop_pipeline"), "prod-a"), [{"op": "replace", "path": "/approval/approver", "value": "oncall"}])

# the environment entry without its own approver group: the tenant's approver passes the general rule,
# so only rule 4 stands between that approver and the drop
prod_without_group := json.remove(cdc_data, ["/envs/prod-a/approvers"])

test_allow_drop_slot_on_prod_with_env_group if {
	cdc.allow with input as prod_drop with data.cdc as cdc_data
}

test_allow_drop_slot_on_prod_outside_hours if {
	night := json.patch(prod_drop, [{"op": "replace", "path": "/now", "value": "2026-10-31T03:00:00Z"}, {"op": "replace", "path": "/approval/expires_at", "value": "2026-10-31T03:30:00Z"}])
	cdc.allow with input as night with data.cdc as cdc_data
}

test_deny_drop_slot_on_prod_without_env_group if {
	bad := json.patch(prod_drop, [{"op": "replace", "path": "/approval/approver", "value": "jdoe"}])
	d := cdc.decision with input as bad with data.cdc as prod_without_group
	d.deny_reasons == ["drop_slot_remnant on a production environment needs an approver from the environment's group"]
}

test_allow_stop_pipeline_on_prod_with_env_group if {
	cdc.allow with input as prod_stop with data.cdc as cdc_data
}

test_deny_stop_pipeline_on_prod_without_env_group if {
	bad := json.patch(prod_stop, [{"op": "replace", "path": "/approval/approver", "value": "jdoe"}])
	d := cdc.decision with input as bad with data.cdc as prod_without_group
	d.deny_reasons == ["stop_pipeline on a production environment needs an approver from the environment's group"]
}

test_allow_stop_pipeline_on_uat if {
	cdc.allow with input as with_env(with_tool("stop_pipeline"), "uat-a") with data.cdc as cdc_data
}

test_deny_ddl_wrong_schema if {
	bad := object.union(with_tool("ensure_raw_table"), {"params": {"env": "test-rig", "schema": "someone_elses", "operations": ["add_columns"]}})
	"ensure_raw_table targets a schema that is not the environment's raw schema" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_ddl_operation_not_allowed if {
	bad := object.union(with_tool("ensure_raw_table"), {"params": {"env": "test-rig", "schema": "rig_schema", "operations": ["drop_table"]}})
	"ensure_raw_table operation is not in the DDL allowlist" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_allow_ddl_on_own_schema if {
	cdc.allow with input as with_tool("ensure_raw_table") with data.cdc as cdc_data
}

test_deny_restart_pods_without_refresh if {
	bad := object.union(with_env(with_tool("restart_pods"), "uat-a"), {"params": {"env": "uat-a", "secret_refresh_confirmed": false}})
	"restart_pods needs a confirmed credential refresh newer than the pod" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_restart_pods_during_repair_begin if {
	bad := object.union(with_tool("restart_pods"), {"params": {"env": "test-rig", "secret_refresh_confirmed": true, "repair_begin_running": true}})
	"restart_pods is not allowed while a repair begin step runs" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_decision_shape if {
	d := cdc.decision with input as good with data.cdc as cdc_data
	d.allow == true
	count(d.deny_reasons) == 0
}

# --- a key or a fact a rule needs is missing: the rule denies (an undefined comparison must not allow) --

test_deny_repair_when_env_does_not_say_armed if {
	data_without := json.remove(cdc_data, ["/envs/prod-a/repair_armed"])
	bad := json.patch(with_env(good, "prod-a"), [{"op": "replace", "path": "/approval/approver", "value": "oncall"}])
	"repair is not armed on this environment" in cdc.deny_reason with input as bad with data.cdc as data_without
}

test_env_that_does_not_say_production_is_production if {
	data_without := json.remove(cdc_data, ["/envs/uat-a/production"])
	night := json.patch(with_env(with_tool("start_bootstrap"), "uat-a"), [{"op": "replace", "path": "/now", "value": "2026-10-28T03:00:00Z"}, {"op": "replace", "path": "/approval/expires_at", "value": "2026-10-28T03:30:00Z"}])
	"start_bootstrap on a production environment is outside business hours" in cdc.deny_reason with input as night with data.cdc as data_without
	cdc.allow with input as night with data.cdc as cdc_data
}

test_deny_ddl_when_env_has_no_schema if {
	data_without := json.remove(cdc_data, ["/envs/test-rig/schema"])
	"the environment has no raw schema in the policy data" in cdc.deny_reason with input as with_tool("ensure_raw_table") with data.cdc as data_without
}

test_deny_restart_pods_when_refresh_fact_missing if {
	bad := with_env(with_tool("restart_pods"), "uat-a")
	not bad.params.secret_refresh_confirmed
	"restart_pods needs a confirmed credential refresh newer than the pod" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

# --- rules 3b and 4b: the state half from the facts the program passes (fail closed) ------------------

with_facts(obj, facts) := object.union(obj, {"params": object.union(obj.params, facts)})

test_deny_repair_without_repairable_fact if {
	bad := with_facts(good, {"stopped_run_present": false, "repair_pending": false})
	"start_repair without a repairable record in the facts (stopped_run_present or repair_pending)" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_allow_repair_with_pending_manifest if {
	ok := with_facts(good, {"stopped_run_present": false, "repair_pending": true})
	cdc.allow with input as ok with data.cdc as cdc_data
}

test_deny_repair_when_facts_missing if {
	bad := json.remove(good, ["/params/stopped_run_present", "/params/repair_pending"])
	"start_repair without a repairable record in the facts (stopped_run_present or repair_pending)" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_remnant_when_slot_attended if {
	bad := with_facts(with_tool("drop_slot_remnant"), {"wal_status": "reserved", "manager_running": true})
	"drop_slot_remnant needs a lost or unattended slot in the facts (wal_status lost, or manager_running false)" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_allow_remnant_when_wal_lost if {
	ok := with_facts(with_tool("drop_slot_remnant"), {"wal_status": "lost", "manager_running": true})
	cdc.allow with input as ok with data.cdc as cdc_data
}

test_deny_remnant_when_facts_missing if {
	bad := json.remove(with_tool("drop_slot_remnant"), ["/params/wal_status", "/params/manager_running"])
	"drop_slot_remnant needs a lost or unattended slot in the facts (wal_status lost, or manager_running false)" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

# --- rules 9 and 4c: a run that can continue is resumed, never torn down ---------------------------

resume := with_facts(with_tool("resume_pipeline"), {"run_can_continue": true, "stopped_run_present": false})

test_allow_resume_on_a_run_that_can_continue if {
	cdc.allow with input as resume with data.cdc as cdc_data
}

test_deny_resume_when_fact_false if {
	bad := with_facts(resume, {"run_can_continue": false})
	not cdc.allow with input as bad with data.cdc as cdc_data
	"resume_pipeline needs a run that can continue in the facts (run_can_continue)" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_resume_when_fact_missing if {
	bad := with_tool("resume_pipeline")
	not cdc.allow with input as bad with data.cdc as cdc_data
	"resume_pipeline needs a run that can continue in the facts (run_can_continue)" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

# A resume truncates nothing and drops nothing: on production it needs the approval of rule 1 (the
# environment's approvers) and no business hours.
test_allow_resume_prod_outside_hours if {
	ok := json.patch(with_env(resume, "prod-a"), [
		{"op": "replace", "path": "/approval/approver", "value": "oncall"},
		{"op": "replace", "path": "/now", "value": "2026-10-31T03:00:00Z"},
		{"op": "replace", "path": "/approval/expires_at", "value": "2026-10-31T03:30:00Z"},
	])
	cdc.allow with input as ok with data.cdc as cdc_data
}

test_deny_resume_prod_approver_outside_group if {
	bad := with_env(resume, "prod-a")
	"approver not permitted" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_teardown_on_a_run_that_can_continue if {
	every tool in ["stop_pipeline", "drop_slot_remnant"] {
		bad := with_facts(with_tool(tool), {"run_can_continue": true})
		not cdc.allow with input as bad with data.cdc as cdc_data
		sprintf("%s on a run that can continue (run_can_continue in the facts): resume it instead", [tool]) in cdc.deny_reason with input as bad with data.cdc as cdc_data
	}
}

test_allow_teardown_when_the_run_cannot_continue if {
	every tool in ["stop_pipeline", "drop_slot_remnant"] {
		ok := with_facts(with_tool(tool), {"run_can_continue": false, "wal_status": "lost"})
		cdc.allow with input as ok with data.cdc as cdc_data
	}
}

# --- missing policy data refuses (an undefined document is not an empty deny set) ------------------

# --- rule 4d: a teardown of a pipeline whose manager runs only when a source TRUNCATE blocks it -----

test_deny_teardown_of_a_live_pipeline if {
	bad := with_facts(with_tool("stop_pipeline"), {"manager_running": true, "run_can_continue": false})
	not cdc.allow with input as bad with data.cdc as cdc_data
	"stop_pipeline needs no running manager in the facts (manager_running false), or a stream blocked by a source TRUNCATE (stream_blocked)" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_allow_teardown_of_a_pipeline_a_truncate_blocks if {
	ok := with_facts(with_tool("stop_pipeline"), {"manager_running": true, "run_can_continue": false, "stream_blocked": "source_truncate"})
	cdc.allow with input as ok with data.cdc as cdc_data
}

test_deny_teardown_when_the_block_is_another_reason if {
	bad := with_facts(with_tool("stop_pipeline"), {"manager_running": true, "run_can_continue": false, "stream_blocked": "something_else"})
	not cdc.allow with input as bad with data.cdc as cdc_data
}

test_deny_teardown_when_manager_fact_missing if {
	bad := json.remove(with_tool("stop_pipeline"), ["/params/manager_running"])
	not cdc.allow with input as bad with data.cdc as cdc_data
	"stop_pipeline needs no running manager in the facts (manager_running false), or a stream blocked by a source TRUNCATE (stream_blocked)" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_truncate_block_does_not_open_the_remnant_drop if {
	bad := with_facts(with_tool("drop_slot_remnant"), {"manager_running": true, "wal_status": "reserved", "stream_blocked": "source_truncate"})
	not cdc.allow with input as bad with data.cdc as cdc_data
}

test_truncate_block_keeps_the_production_approver_rule if {
	bad := with_env(with_facts(with_tool("stop_pipeline"), {"manager_running": true, "stream_blocked": "source_truncate"}), "prod-a")
	"stop_pipeline on a production environment needs an approver from the environment's group" in cdc.deny_reason with input as bad with data.cdc as cdc_data
}

test_deny_when_policy_data_absent if {
	not cdc.allow with input as good with data.cdc as {}
	"policy data missing: data.cdc.tenants" in cdc.deny_reason with input as good with data.cdc as {}
	"policy data missing: data.cdc.envs" in cdc.deny_reason with input as good with data.cdc as {}
}

test_deny_when_tenants_absent if {
	partial := object.remove(cdc_data, ["tenants"])
	not cdc.allow with input as good with data.cdc as partial
	"policy data missing: data.cdc.tenants" in cdc.deny_reason with input as good with data.cdc as partial
}

test_deny_ddl_without_allowlist if {
	partial := object.remove(cdc_data, ["ddl_allowlist"])
	ddl := with_tool("ensure_raw_table")
	cdc.allow with input as ddl with data.cdc as cdc_data
	not cdc.allow with input as ddl with data.cdc as partial
	"policy data missing: data.cdc.ddl_allowlist" in cdc.deny_reason with input as ddl with data.cdc as partial
}

# Smoke tests against the shipped example document (../data.json, loaded by `opa test` as the data
# root): no `with data.cdc` override, so a broken or drifted example fails the policy-test job in
# seconds instead of waiting for the Go test in bazel. The cases above carry their own fixture.
example_input := {
	"tenant": "default",
	"tool": "mark",
	"code_hash": "sha256:feed",
	"params": {"env": "test-rig"},
	"now": "2026-10-28T10:10:00Z",
	"approval": {
		"approver": "anonymous",
		"approved_at": "2026-10-28T10:09:00Z",
		"code_hash": "sha256:feed",
		"expires_at": "2026-10-28T10:20:00Z",
	},
}

test_example_data_allows_marker_on_rig if {
	cdc.allow with input as example_input
}

test_example_data_denies_unreviewed_tool if {
	bad := object.union(example_input, {"tool": "drop_everything"})
	not cdc.allow with input as bad
	"tool is not a reviewed cdc operation" in cdc.deny_reason with input as bad
}

test_example_data_denies_env_outside_tenant_list if {
	bad := object.union(example_input, {"params": {"env": "example-uat"}})
	not cdc.allow with input as bad
	"environment is not in the tenant's list" in cdc.deny_reason with input as bad
}

test_example_data_denies_empty_input if {
	not cdc.allow with input as {}
}
