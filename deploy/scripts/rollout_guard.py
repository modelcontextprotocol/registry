"""Read-only rollout barriers for the two hosted standalone Gateway stacks."""
import os
import subprocess
import sys
import time

from production_apply import Blocked, require
from production_gateway import read_json

EDGE = 'registry-edge'
GRAFANA = 'registry-edge-grafana'
CONTROLLER = 'registry-gateway-canary'
GATEWAY_LABEL = 'gateway.networking.k8s.io/gateway-name'
APP = 'mcp-registry'
PUBLISHER = 'mcp-registry-catalog-publisher'


def kubectl(environment, namespace, resources, env, selector=None):
    require(environment in ('staging', 'prod'), 'rollout-environment')
    project = 'mcp-registry-' + environment
    args = ['kubectl', '--context', f'gke_{project}_us-central1-b_{project}',
            '--request-timeout=20s', '-n', namespace, 'get', resources, '-o', 'json']
    if selector:
        args += ['-l', selector]
    return read_json(args, env=env)['items']


def settled(deployment, pods):
    """Deployment availability alone excludes terminating pods still reserving capacity."""
    meta, spec = deployment['metadata'], deployment['spec']
    status = deployment.get('status', {})
    count = spec['replicas']
    if (count < 1 or meta.get('deletionTimestamp') or spec.get('paused')
            or status.get('observedGeneration') != meta['generation']
            or status.get('terminatingReplicas', 0) or status.get('unavailableReplicas', 0)
            or any(status.get(k) != count for k in ('replicas', 'updatedReplicas', 'readyReplicas', 'availableReplicas'))):
        return False
    return len(pods) == count and all(
        not p['metadata'].get('deletionTimestamp')
        and p.get('status', {}).get('phase') == 'Running'
        and any(c['type'] == 'Ready' and c['status'] == 'True' for c in p['status'].get('conditions', []))
        for p in pods)


def workloads_ready(items, label, expected):
    deployments = {o['metadata']['name']: o for o in items if o['kind'] == 'Deployment'}
    pods = [o for o in items if o['kind'] == 'Pod']
    if set(deployments) != set(expected.values()):
        return False
    for value, name in expected.items():
        selected = [p for p in pods if p['metadata'].get('labels', {}).get(label) == value]
        if not settled(deployments[name], selected):
            return False
    return all(p['metadata'].get('labels', {}).get(label) in expected for p in pods)


def application_ready(environment, env):
    names = {APP: APP}
    if env.get('REGISTRY_WAIT_FOR_PUBLISHER') == 'true':
        names[PUBLISHER] = PUBLISHER
    items = kubectl(environment, 'default', 'deployments,pods', env, f'app in ({",".join(names)})')
    return workloads_ready(items, 'app', names)


def proxies_ready(items, grafana_replicas, after):
    gateways = {o['metadata']['name']: o for o in items if o['kind'] == 'Gateway'}
    proxies = {o['metadata']['name']: o for o in items if o['kind'] == 'NginxProxy'}
    deployments = {o['metadata']['name']: o['spec'] for o in items if o['kind'] == 'Deployment'}
    expected = {EDGE: EDGE + '-' + CONTROLLER}
    # Allow the first prepare apply to create the Gateway. An out-of-band
    # Grafana test must be removed before the shared stack can roll the app.
    if grafana_replicas and (after or GRAFANA in gateways):
        expected[GRAFANA] = GRAFANA + '-' + CONTROLLER
    if set(gateways) != set(expected) or set(proxies) != set(expected) or not workloads_ready(items, GATEWAY_LABEL, expected):
        return False
    for name, gateway in gateways.items():
        meta = gateway['metadata']
        if meta.get('deletionTimestamp') or not any(
                c['type'] == 'Programmed' and c['status'] == 'True' and c.get('observedGeneration') == meta['generation']
                for c in gateway.get('status', {}).get('conditions', [])):
            return False
        # A healthy previous revision can linger while Gateway Fabric reconciles.
        proxy = proxies[name]
        desired = proxy['spec']['kubernetes']['deployment']['container']
        image = desired['image']
        containers = deployments[expected[name]]['template']['spec']['containers']
        if proxy['metadata'].get('deletionTimestamp') or not any(
                c['name'] == 'nginx' and c['image'] == f"{image['repository']}:{image['tag']}"
                and c['resources']['requests'] == desired['resources']['requests'] for c in containers):
            return False
    if after and grafana_replicas:
        name = expected[GRAFANA]
        if any(o['kind'] == 'HorizontalPodAutoscaler' and o['spec']['scaleTargetRef']['name'] == name for o in items):
            return False
        spec = deployments[name]
        if spec['replicas'] != grafana_replicas or spec['strategy'].get('rollingUpdate') != {'maxSurge': 1, 'maxUnavailable': 0}:
            return False
    return True


def gateway_ready(environment, env, grafana_replicas, after):
    control = kubectl(environment, CONTROLLER, 'deployments,pods', env, 'app.kubernetes.io/instance=' + CONTROLLER)
    if not workloads_ready(control, 'app.kubernetes.io/instance', {CONTROLLER: CONTROLLER}):
        return False
    items = kubectl(environment, 'ingress-nginx',
                    'gateways.gateway.networking.k8s.io,nginxproxies.gateway.nginx.org,deployments,pods,hpa', env)
    return proxies_ready(items, grafana_replicas, after)


def wait_until_ready(check, phase, timeout=600):
    # A controller can report the previous healthy Deployment immediately
    # after its parent CR changes. Require consecutive settled observations.
    deadline = time.monotonic() + timeout
    since = None
    while time.monotonic() < deadline:
        if check():
            if since is None:
                since = time.monotonic()
            elif time.monotonic() - since >= 15:
                return
        else:
            since = None
        time.sleep(5)
    raise Blocked('rollout-timeout-' + phase)


def apply_with_guard(environment, config, directory, env, apply):
    def setting(key):
        return config.get('mcp-registry:' + key, {}).get('value', '')

    if not (setting('gatewayStagingStandalone') == 'true' or setting('gatewayProductionPhase') == 'standalone'):
        return apply(env)
    project = 'mcp-registry-' + environment
    require(config['gcp:project']['value'] == project, 'rollout-project')
    replicas = (2 if environment == 'prod' else 1) if setting('gatewayGrafanaPhase') else 0
    publisher = setting('enableAICatalog') == 'true' and setting('sharedAICatalog') == 'true'
    env = dict(env, KUBECONFIG=str(directory / 'rollout-kubeconfig'), REGISTRY_WAIT_FOR_PUBLISHER=str(publisher).lower())
    subprocess.run(['gcloud', 'container', 'clusters', 'get-credentials', project, '--project', project,
                    '--zone', 'us-central1-b'], env=env, capture_output=True, timeout=60, check=True)
    print('Waiting for previous gateway rollouts and drains.', flush=True)
    wait_until_ready(lambda: gateway_ready(environment, env, replicas, False), 'prior-gateway')
    apply(env)
    print('Waiting for Gateway Fabric to finish proxy rollouts and drains.', flush=True)
    wait_until_ready(lambda: gateway_ready(environment, env, replicas, True), 'gateway')


if __name__ == '__main__':
    # Called by the Pulumi dependency between the application and gateway.
    wait_until_ready(lambda: application_ready(sys.argv[1], os.environ), 'application')
