# Live-cluster scenarios

Seven workloads for an end-to-end check of the operator on a real cluster
(verified on kind v0.27.0 / Kubernetes v1.32.2, single node).

| Manifest | Expected suggestion | Expected outcome after approval |
| --- | --- | --- |
| `01-image-typo.yaml` | `ImagePullFailure` / `fix_image` | Deployment patched to the approved image, `Resolved` after rollout |
| `02-crashloop.yaml` | `CrashLoopBackOff` / `investigate` | No automated change |
| `03-oom.yaml` | `OOMKilled` / `increase_memory`* | Even 2x (64Mi) is not enough: the new revision OOMs again and the change is `RolledBack` to 32Mi |
| `04-missing-secret.yaml` | `CreateContainerConfigError` / `investigate` | `Failed`, workload untouched |
| `05-bare-pod-typo.yaml` | `ImagePullFailure` / `fix_image` | `Failed`: not owned by a Deployment, Pod untouched |
| `06-healthy.yaml` | none | — |
| `07-oom-fixable.yaml` | `OOMKilled` / `increase_memory`* | Approve the pre-filled 48Mi: `Resolved` after the rollout and the OOM-free window |

\* Only with `examples/node-reader-rbac.yaml` applied; otherwise `investigate`.
Pass `--memory-soak=2m` to shorten the observation window for a demo.

```sh
kind create cluster --name aiops
CGO_ENABLED=0 GOOS=linux go build -o operator . && docker build -t ai-operator:dev .
kind load docker-image ai-operator:dev --name aiops
kubectl apply -f crd.yaml -f rbac.yaml -f deployment.yaml
kubectl apply -f chaos/
kubectl get fixsuggestions -w
```

Approve the image fix through the review API:

```sh
kubectl port-forward deploy/ai-operator 8081:8081 &
curl -X POST -d image=nginx:1.27-alpine -d approvedBy=<you> \
  http://127.0.0.1:8081/suggestions/<name>/approve
```

Each failing workload produces one suggestion: the crash-loop container's first
`Error` exit and its later `CrashLoopBackOff` are one incident. To see replica
grouping, scale `chaos-image-typo` to 3 replicas; to see `causedBy`, approve an
image that does not exist, then approve the follow-up with a real one.

Clean up with `kubectl delete -f chaos/` or `kind delete cluster --name aiops`.
