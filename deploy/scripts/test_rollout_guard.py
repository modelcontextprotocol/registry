import copy
from pathlib import Path
import unittest
from unittest.mock import patch

from production_apply import Blocked
import rollout_guard as guard


def workload(name, value, count=1, label=guard.GATEWAY_LABEL):
    deployment = {'kind': 'Deployment', 'metadata': {'name': name, 'generation': 2},
                  'spec': {'replicas': count, 'strategy': {'rollingUpdate': {'maxSurge': 1, 'maxUnavailable': 0}}},
                  'status': {'observedGeneration': 2, 'replicas': count, 'updatedReplicas': count,
                             'readyReplicas': count, 'availableReplicas': count}}
    pod = {'kind': 'Pod', 'metadata': {'labels': {label: value}},
           'status': {'phase': 'Running', 'conditions': [{'type': 'Ready', 'status': 'True'}]}}
    return [deployment] + [copy.deepcopy(pod) for _ in range(count)]


def gateway(name, count=1):
    proxy = {'kind': 'NginxProxy', 'metadata': {'name': name}, 'spec': {'kubernetes': {'deployment': {'container': {
        'image': {'repository': 'nginx', 'tag': 'new'}, 'resources': {'requests': {'cpu': '100m'}}}}}}}
    resources = workload(name + '-' + guard.CONTROLLER, name, count)
    resources[0]['spec']['template'] = {'spec': {'containers': [
        {'name': 'nginx', 'image': 'nginx:new', 'resources': {'requests': {'cpu': '100m'}}}]}}
    return [{'kind': 'Gateway', 'metadata': {'name': name, 'generation': 2}, 'status': {'conditions': [
        {'type': 'Programmed', 'status': 'True', 'observedGeneration': 2}]}}, proxy] + resources


class RolloutTests(unittest.TestCase):
    def test_rollout_must_finish_and_release_draining_pods(self):
        deployment, pod = workload('registry', 'registry')
        self.assertTrue(guard.settled(deployment, [pod]))
        for field in ('observedGeneration', 'replicas', 'updatedReplicas', 'readyReplicas', 'availableReplicas',
                      'terminatingReplicas', 'unavailableReplicas'):
            with self.subTest(field=field):
                changed = copy.deepcopy(deployment)
                changed['status'][field] = 0 if field in deployment['status'] else 1
                self.assertFalse(guard.settled(changed, [pod]))
        draining = copy.deepcopy(pod)
        draining['metadata']['deletionTimestamp'] = 'now'
        self.assertFalse(guard.settled(deployment, [pod, draining]))
        self.assertFalse(guard.settled(deployment, [draining]))
        pod['status']['phase'] = 'Pending'
        self.assertFalse(guard.settled(deployment, [pod]))

    def test_both_application_deployments_must_settle(self):
        env = {'REGISTRY_WAIT_FOR_PUBLISHER': 'true'}
        items = workload(guard.APP, guard.APP, label='app')
        with patch.object(guard, 'kubectl', return_value=items):
            self.assertFalse(guard.application_ready('staging', env))
            items.extend(workload(guard.PUBLISHER, guard.PUBLISHER, label='app'))
            self.assertTrue(guard.application_ready('staging', env))
            items[-1]['metadata']['deletionTimestamp'] = 'now'
            self.assertFalse(guard.application_ready('staging', env))

    def test_healthy_old_proxy_does_not_release_next_deployment(self):
        items = gateway(guard.EDGE)
        items[2]['spec']['template']['spec']['containers'][0]['image'] = 'nginx:old'
        for after in (True, False):
            self.assertFalse(guard.proxies_ready(items, 0, after))

    def test_prepare_and_existing_gateway_are_distinguished(self):
        items = gateway(guard.EDGE)
        self.assertTrue(guard.proxies_ready(items, 0, True))
        self.assertTrue(guard.proxies_ready(items, 2, False))
        self.assertFalse(guard.proxies_ready(items, 2, True))
        items += gateway(guard.GRAFANA, 2)
        self.assertFalse(guard.proxies_ready(items, 0, False))  # Out-of-band test.
        self.assertFalse(guard.proxies_ready(items, 1, True))
        self.assertTrue(guard.proxies_ready(items, 2, True))
        hpa = {'kind': 'HorizontalPodAutoscaler', 'spec': {'scaleTargetRef': {'name': items[-3]['metadata']['name']}}}
        self.assertFalse(guard.proxies_ready(items + [hpa], 2, True))
        items[-3]['spec']['strategy']['rollingUpdate']['maxSurge'] = 0
        self.assertFalse(guard.proxies_ready(items, 2, True))
        items[0]['status']['conditions'][0]['observedGeneration'] = 1
        self.assertFalse(guard.proxies_ready(items, 2, False))

    def test_transient_readiness_resets_the_wait(self):
        clock = [0]
        checks = iter([True, True, False, True, True, True, True])
        with patch.object(guard.time, 'monotonic', lambda: clock[0]), patch.object(
                guard.time, 'sleep', lambda delay: clock.__setitem__(0, clock[0] + delay)):
            guard.wait_until_ready(lambda: next(checks), 'test')
            self.assertEqual(clock[0], 30)
            with self.assertRaisesRegex(Blocked, 'rollout-timeout-application'):
                guard.wait_until_ready(lambda: False, 'application', timeout=20)

    @patch.object(guard.subprocess, 'run')
    def test_apply_is_bracketed_and_a_stalled_gateway_blocks_it(self, credentials):
        for env in ('staging', 'prod'):
            config = {'gcp:project': {'value': 'mcp-registry-' + env},
                      'mcp-registry:gatewayGrafanaPhase': {'value': 'prepare'}}
            if env == 'staging':
                config['mcp-registry:gatewayStagingStandalone'] = {'value': 'true'}
            else:
                config['mcp-registry:gatewayProductionPhase'] = {'value': 'standalone'}
            order = []

            def apply(settings):
                self.assertEqual(settings['KUBECONFIG'], '/private/rollout-kubeconfig')
                order.append('apply')

            def record(environment, settings, replicas, after):
                self.assertEqual(replicas, 2 if environment == 'prod' else 1)
                order.append('after' if after else 'before')
                return True

            with patch.object(guard, 'wait_until_ready', lambda check, phase: check()), patch.object(
                    guard, 'gateway_ready', record):
                guard.apply_with_guard(env, config, Path('/private'), {}, apply)
                self.assertEqual(order, ['before', 'apply', 'after'])
                self.assertIn('mcp-registry-' + env, credentials.call_args.args[0])
            with patch.object(guard, 'wait_until_ready', side_effect=Blocked('stalled')), self.assertRaises(Blocked):
                guard.apply_with_guard(env, config, Path('/private'), {}, apply)
            self.assertEqual(order.count('apply'), 1)
