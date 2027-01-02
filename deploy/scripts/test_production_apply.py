import contextlib
import copy
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest

from production_apply import INGRESS_DEPLOYMENT, INGRESS_HPA, ANTI_AFFINITY, APP, COMPLETED_HOOKS, HPA, HPA_SPEC, POOL_MAX, POOL_MIN, WORKERS, Blocked, quiet, validate_preview, parse_preview_events, apply_failure_category, apply_error_messages, dependency_signature, decode_plan, reconcile_plan_dependencies, targeted_refresh_args


def app_inputs(prepared):
    app = {"name": "mcp-registry", "image": "fixture:1.8.7", "resources": {"requests": {"cpu": "800m", "memory": "512Mi"}, "limits": {"memory": "1Gi"}}, "env": [{"name": "UNCHANGED", "value": "private-sentinel"}]}
    spec = {"replicas": 2, "template": {"spec": {"containers": [app]}}}
    if prepared:
        spec["minReadySeconds"] = 35
        spec["template"]["spec"].update({"terminationGracePeriodSeconds": 30, "affinity": copy.deepcopy(ANTI_AFFINITY)})
        app["resources"]["requests"]["cpu"] = "1200m"
        app["env"].extend([{"name": POOL_MAX, "value": "30"}, {"name": POOL_MIN, "value": "5"}])
    return {"apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": "mcp-registry", "namespace": "default"}, "spec": spec}


def step(urn, before, after, op="update"):
    return {"urn": urn, "op": op, "oldState": {"inputs": before} if before else None, "newState": {"inputs": after} if after else None}


def preview(steps):
    return {"steps": steps, "changeSummary": {"update": len(steps)}}


def hpa_inputs():
    return {"apiVersion": "autoscaling/v2", "kind": "HorizontalPodAutoscaler", "metadata": {"name": "mcp-registry", "namespace": "default"}, "spec": copy.deepcopy(HPA_SPEC)}


class PrivateProductionPreview(unittest.TestCase):
    def test_prepare_exact_app_and_worker_changes(self):
        changes = [step(APP, app_inputs(False), app_inputs(True)), step(WORKERS, {"nodeCount": 2, "autoscaling": {"minNodeCount": 2, "maxNodeCount": 3}}, {"nodeCount": 2, "autoscaling": {"minNodeCount": 2, "maxNodeCount": 4}})]
        self.assertEqual(validate_preview(preview(changes), "prepare"), ["application scaling settings", "worker autoscaling ceiling"])

    def test_activation_only_bounded_hpa(self):
        self.assertEqual(validate_preview(preview([step(HPA, None, hpa_inputs(), "create")]), "enabled"), ["bounded application autoscaler"])
        invalid = hpa_inputs()
        invalid["spec"]["maxReplicas"] = 5
        with self.assertRaises(Blocked):
            validate_preview(preview([step(HPA, None, invalid, "create")]), "enabled")

    def test_unrelated_app_changes_fail_closed(self):
        for field in ("image", "secret", "memory", "affinity"):
            after = app_inputs(True)
            container = after["spec"]["template"]["spec"]["containers"][0]
            if field == "image":
                container["image"] = "fixture:unreviewed"
            elif field == "secret":
                container["env"][0]["value"] = "changed-private-sentinel"
            elif field == "memory":
                container["resources"]["limits"]["memory"] = "2Gi"
            else:
                after["spec"]["template"]["spec"]["affinity"] = {}
            with self.subTest(field=field), self.assertRaises(Blocked):
                validate_preview(preview([step(APP, app_inputs(False), after)]), "prepare")

    def test_node_count_or_minimum_cannot_change(self):
        before = {"nodeCount": 3, "autoscaling": {"minNodeCount": 2, "maxNodeCount": 3}}
        for field in ("nodeCount", "minNodeCount"):
            after = copy.deepcopy(before)
            after["autoscaling"]["maxNodeCount"] = 4
            if field == "nodeCount":
                after[field] = 2
            else:
                after["autoscaling"][field] = 3
            with self.subTest(field=field), self.assertRaises(Blocked):
                validate_preview(preview([step(WORKERS, before, after)]), "prepare")

    def test_deletions_replacements_and_other_resources_block(self):
        for change in (step(APP, app_inputs(False), None, "delete"), step(APP, app_inputs(False), app_inputs(True), "replace"), step("private-database-urn", {}, {}, "update")):
            with self.subTest(op=change["op"]), self.assertRaises(Blocked):
                validate_preview(preview([change]), "prepare")

    def test_hpa_removal_and_legacy_rollback(self):
        validate_preview(preview([step(HPA, hpa_inputs(), None, "delete")]), "prepare")
        validate_preview(preview([step(APP, app_inputs(True), app_inputs(False))]), "off")

    def test_empty_or_failed_preview_is_not_a_pass(self):
        for value in ({}, {"steps": [], "changeSummary": {}}, {"steps": [{"op": "same", "urn": APP}], "changeSummary": {"same": 1}, "maybeCorrupt": True}):
            with self.assertRaises(Blocked):
                validate_preview(value, "prepare")

    def test_refresh_status_updates_are_not_planned_changes(self):
        events = [
            {"resourcePreEvent": {"metadata": {"op": "refresh", "urn": "private-other-resource"}}},
            {"resOutputsEvent": {"metadata": {"op": "update", "urn": "private-other-resource"}}},
            {"resourcePreEvent": {"metadata": {"op": "create", "urn": HPA, "new": {"inputs": hpa_inputs()}}}},
            {"summaryEvent": {"resourceChanges": {"create": 1}, "maybeCorrupt": False}},
        ]
        parsed = parse_preview_events("\n".join(json.dumps(e) for e in events))
        self.assertEqual(validate_preview(parsed, "enabled"), ["bounded application autoscaler"])
        events.insert(2, {"resourcePreEvent": {"metadata": {"op": "update", "urn": "private-other-resource", "old": {}, "new": {}}}})
        with self.assertRaises(Blocked):
            validate_preview(parse_preview_events("\n".join(json.dumps(e) for e in events)), "enabled")

    def test_truncated_stream_is_not_a_pass(self):
        with self.assertRaises(Blocked):
            parse_preview_events(json.dumps({"resourcePreEvent": {"metadata": {"op": "same", "urn": APP}}}))

    def test_only_unchanged_completed_ttl_hooks_can_be_excluded(self):
        urn = sorted(COMPLETED_HOOKS)[0]
        inputs = {"metadata": {"name": "fixture"}, "spec": {"ttlSecondsAfterFinished": 0}}
        previous = {urn: {"inputs": copy.deepcopy(inputs), "outputs": {"status": {"succeeded": 1, "completionTime": "fixture"}}}}
        change = step(urn, None, copy.deepcopy(inputs), "create")
        validate_preview(preview([change]), "prepare", completed_hooks=previous)
        # The actual targeted plan must still reject the setup job.
        with self.assertRaises(Blocked):
            validate_preview(preview([change]), "prepare")
        change["newState"]["inputs"]["spec"]["template"] = {"changed": True}
        with self.assertRaises(Blocked):
            validate_preview(preview([change]), "prepare", completed_hooks=previous)
        change["newState"]["inputs"] = inputs
        previous[urn]["outputs"]["status"]["succeeded"] = 0
        with self.assertRaises(Blocked):
            validate_preview(preview([change]), "prepare", completed_hooks=previous)

    def test_unchanged_rbac_is_excluded_only_from_full_review(self):
        urn = "fixture-role"
        inputs = {"metadata": {"name": "fixture"}, "rules": []}
        previous = {urn: {"type": "kubernetes:rbac.authorization.k8s.io/v1:Role", "inputs": copy.deepcopy(inputs)}}
        change = step(urn, copy.deepcopy(inputs), copy.deepcopy(inputs))
        validate_preview(preview([change]), "prepare", completed_hooks=previous)
        with self.assertRaises(Blocked):
            validate_preview(preview([change]), "prepare")
        change["newState"]["inputs"]["rules"] = [{"verbs": ["*"]}]
        with self.assertRaises(Blocked):
            validate_preview(preview([change]), "prepare", completed_hooks=previous)

    def test_dependency_reconciliation_preserves_all_other_constraints(self):
        goal = {"type": "fixture:Resource", "name": "fixture", "custom": True, "provider": "fixed", "dependencies": ["old"], "inputDiff": {"updates": {"fixed": "value"}}}
        original = {"resourcePlans": {"untargeted": {"goal": goal, "steps": ["same"], "state": {"fixed": "output"}, "seed": "fixed"}}}
        full = copy.deepcopy(original)
        full["resourcePlans"]["untargeted"]["goal"]["dependencies"] = ["new"]
        full["resourcePlans"]["untargeted"]["goal"]["inputDiff"] = {"updates": {"must_not_copy": True}}
        changed, names = reconcile_plan_dependencies(full, original)
        self.assertEqual(names, ["untargeted"])
        expected = copy.deepcopy(original)
        expected["resourcePlans"]["untargeted"]["goal"]["dependencies"] = ["new"]
        self.assertEqual(changed, expected)
        self.assertEqual(original["resourcePlans"]["untargeted"]["goal"]["dependencies"], ["old"])

    def test_dependency_reconciliation_rejects_targets_and_identity_changes(self):
        for urn, kind, identity_change in [(APP, "kubernetes:apps/v1:Deployment", False), ("provider", "pulumi:providers:kubernetes", False), ("other", "fixture:Resource", True)]:
            original = {"resourcePlans": {urn: {"goal": {"type": kind, "provider": "fixed", "dependencies": ["old"]}, "steps": ["same"]}}}
            full = copy.deepcopy(original)
            full["resourcePlans"][urn]["goal"]["dependencies"] = ["new"]
            if identity_change:
                full["resourcePlans"][urn]["goal"]["provider"] = "changed"
            with self.assertRaises(Blocked):
                reconcile_plan_dependencies(full, original)

    def test_refresh_omitted_only_for_new_hpa_target(self):
        self.assertEqual(targeted_refresh_args("enabled", {}), ["--refresh=false"])
        self.assertEqual(targeted_refresh_args("enabled", {HPA: {}}), ["--refresh"])
        for phase in ("prepare", "off"):
            self.assertEqual(targeted_refresh_args(phase, {}), ["--refresh"])

    def test_versioned_plan_schema(self):
        self.assertEqual(decode_plan(json.dumps({"version": 1, "plan": {"resourcePlans": {}}})), {"resourcePlans": {}})
        with self.assertRaises(Blocked):
            decode_plan(json.dumps({"version": 2, "plan": {"resourcePlans": {}}}))

    def test_dependency_comparison_ignores_order(self):
        self.assertEqual(dependency_signature({"propertyDependencies": {"metadata": []}}), dependency_signature({}))
        self.assertEqual(dependency_signature({"dependencies": ["a", "b"]}), dependency_signature({"dependencies": ["b", "a"]}))
        self.assertNotEqual(dependency_signature({"dependencies": ["a"]}), dependency_signature({"dependencies": ["b"]}))

    def test_only_actual_error_diagnostics_are_classified(self):
        events = [
            {"resourcePreEvent": {"metadata": {"inputs": {"private": "forbidden conflict timeout invalid"}}}},
            {"diagnosticEvent": {"severity": "info", "message": "dependency timeout"}},
            {"diagnosticEvent": {"severity": "error", "message": "private resource violates plan: secret-value"}},
        ]
        text = "\n".join(json.dumps(e) for e in events)
        self.assertEqual(apply_failure_category(apply_error_messages(text, "")), "plan-constraint")
        self.assertEqual(apply_error_messages(json.dumps(events[0]), ""), "")

    def test_apply_failure_categories_never_echo_details(self):
        self.assertEqual(apply_failure_category("application rollout guard failed before gateway update"), "application-rollout")
        self.assertEqual(apply_failure_category("private resource violates plan: secret-value"), "plan-constraint")
        self.assertEqual(apply_failure_category("unknown private diagnostic secret-value"), "unclassified")
        self.assertEqual(apply_failure_category("field manager conflict with secret-value"), "field-ownership")

    def test_child_errors_do_not_echo_private_output(self):
        captured = io.StringIO()
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stdout(captured), contextlib.redirect_stderr(captured):
            with self.assertRaisesRegex(Blocked, "fixture-failed"):
                quiet([sys.executable, "-c", "import sys; print('private-sentinel'); print('private-sentinel',file=sys.stderr); sys.exit(1)"], Path(directory), "fixture", os.environ)
        self.assertEqual(captured.getvalue(), "")
        self.assertFalse(Path(directory).exists())



class PrivateIngressPromotion(unittest.TestCase):
    def fixtures(self):
        deployment = {"metadata": {"name": "ingress-nginx-controller"}, "spec": {"replicas": 3, "template": {"spec": {"containers": [{"name": "controller", "image": "unchanged", "resources": {"requests": {"cpu": "1000m", "memory": "512Mi"}}}]}}}}
        hpa = {"metadata": {"name": "ingress-nginx-controller"}, "spec": copy.deepcopy(HPA_SPEC)}
        hpa["spec"].update({"minReplicas": 3, "maxReplicas": 8})
        hpa["spec"]["metrics"][0]["resource"]["target"]["averageUtilization"] = 56
        hpa["spec"]["scaleTargetRef"]["name"] = "ingress-nginx-controller"
        worker = {"nodeCount": 2, "autoscaling": {"minNodeCount": 2, "maxNodeCount": 4}}
        after_deployment, after_hpa, after_worker = copy.deepcopy((deployment, hpa, worker))
        after_deployment["spec"]["template"]["spec"]["containers"][0]["resources"]["requests"]["cpu"] = "800m"
        after_hpa["spec"]["maxReplicas"] = 8
        after_hpa["spec"]["metrics"][0]["resource"]["target"]["averageUtilization"] = 70
        after_worker["autoscaling"]["maxNodeCount"] = 5
        return [step(INGRESS_DEPLOYMENT, deployment, after_deployment), step(INGRESS_HPA, hpa, after_hpa), step(WORKERS, worker, after_worker)]

    def test_restores_reservation_while_retaining_scaling_headroom(self):
        self.assertEqual(validate_preview(preview(self.fixtures()), "enabled", ingress_scaling=True), ["bounded ingress autoscaler", "ingress scheduling reservation", "worker autoscaling ceiling"])

    def test_kubernetes_canonical_cpu_quantities(self):
        changes = self.fixtures()
        changes[0]["oldState"]["inputs"]["spec"]["template"]["spec"]["containers"][0]["resources"]["requests"]["cpu"] = "1"
        changes[0]["newState"]["inputs"]["spec"]["template"]["spec"]["containers"][0]["resources"]["requests"]["cpu"] = "0.8"
        validate_preview(preview(changes), "enabled", ingress_scaling=True)

    def test_accepts_reconciliation_after_reservation_restore(self):
        changes = self.fixtures()
        for change in changes:
            change["oldState"] = copy.deepcopy(change["newState"])
        validate_preview(preview(changes), "enabled", ingress_scaling=True)

    def test_blocks_unrelated_and_incomplete_changes(self):
        for field in ("image", "memory", "replicas", "target", "min", "max", "spread", "worker-min", "worker-count", "app", "delete", "replace", "cpu", "old-cpu"):
            changes = self.fixtures()
            pod = changes[0]["newState"]["inputs"]["spec"]["template"]["spec"]["containers"][0]
            if field == "image": pod["image"] = "changed"
            elif field == "memory": pod["resources"]["requests"]["memory"] = "1Gi"
            elif field == "cpu": pod["resources"]["requests"]["cpu"] = "1200m"
            elif field == "old-cpu": pod["resources"]["requests"]["cpu"] = "1"
            elif field == "spread": changes[0]["newState"]["inputs"]["spec"]["template"]["spec"]["topologySpreadConstraints"] = []
            elif field == "replicas": changes[0]["newState"]["inputs"]["spec"]["replicas"] = 4
            elif field == "target": changes[1]["newState"]["inputs"]["spec"]["metrics"][0]["resource"]["target"]["averageUtilization"] = 56
            elif field == "min": changes[1]["newState"]["inputs"]["spec"]["minReplicas"] = 4
            elif field == "max": changes[1]["newState"]["inputs"]["spec"]["maxReplicas"] = 6
            elif field == "worker-min": changes[2]["newState"]["inputs"]["autoscaling"]["minNodeCount"] = 3
            elif field == "worker-count": changes[2]["newState"]["inputs"]["nodeCount"] = 3
            elif field == "app": changes.append(step(APP, app_inputs(True), app_inputs(True)))
            else: changes[0]["op"] = field
            with self.subTest(field=field), self.assertRaises(Blocked):
                validate_preview(preview(changes), "enabled", ingress_scaling=True)


class PrivateBurstHeadroom(PrivateIngressPromotion):
    def headroom(self):
        changes = self.fixtures()[1:]
        for change in changes:
            change['oldState'] = copy.deepcopy(change['newState'])
        changes[0]['newState']['inputs']['spec']['maxReplicas'] = 16
        changes[1]['newState']['inputs']['autoscaling']['maxNodeCount'] = 7
        return changes

    def test_headroom_preserves_minimum_and_all_other_inputs(self):
        changes = self.headroom()
        self.assertEqual(validate_preview(preview(changes), 'enabled', ingress_scaling=True, burst_headroom=True), ['bounded ingress autoscaler', 'worker autoscaling ceiling'])
        for index, field, value in [(0, 'minReplicas', 4), (0, 'maxReplicas', 17)]:
            invalid = copy.deepcopy(changes)
            invalid[index]['newState']['inputs']['spec'][field] = value
            with self.assertRaises(Blocked):
                validate_preview(preview(invalid), 'enabled', ingress_scaling=True, burst_headroom=True)
        with self.assertRaises(Blocked):
            validate_preview(preview(changes + self.fixtures()[:1]), 'enabled', ingress_scaling=True, burst_headroom=True)
        with self.assertRaises(Blocked):
            validate_preview(preview(changes), 'enabled', ingress_scaling=True)


if __name__ == "__main__":
    unittest.main()
