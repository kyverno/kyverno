// Create pods through `kubectl proxy`, which handles API server authentication.
// The k6/x/kubernetes extension is archived and no longer in the k6 extension
// registry, so this script uses the built-in k6/http module instead.
import http from 'k6/http';
import { check } from 'k6';

const apiServer = __ENV.K8S_API_URL || 'http://127.0.0.1:8001';

// Fail the run if pod creation fails broadly, for example because of a proxy or
// authorization error, while tolerating occasional failures under load.
export const options = {
    thresholds: {
        checks: ['rate>=0.99'],
    },
};

const podSpec = {
    apiVersion: "v1",
    kind: "Pod",
    metadata: {
        generateName: "busybox",
        namespace: "testns"
    },
    spec: {
        containers: [
            {
                name: "busybox",
                image: "busybox",
                command: ["sh", "-c", "sleep 30"]
            }
        ],
        affinity: {
            nodeAffinity: {
                requiredDuringSchedulingIgnoredDuringExecution: {
                    nodeSelectorTerms: [
                        {
                            matchExpressions: [
                                {
                                    key: "type",
                                    operator: "In",
                                    values: ["kwok"],
                                }
                            ]
                        }
                    ]
                }
            }
        },
        tolerations: [
            {
                key: "kwok.x-k8s.io/node",
                operator: "Exists",
                effect: "NoSchedule",
            }
        ]
    }
}

export default function () {
    const res = http.post(
        `${apiServer}/api/v1/namespaces/${podSpec.metadata.namespace}/pods`,
        JSON.stringify(podSpec),
        { headers: { 'Content-Type': 'application/json' } },
    );
    check(res, { 'pod created': (r) => r.status === 201 });
}
