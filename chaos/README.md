# Live-cluster scenarios

Six workloads for an end-to-end check of the operator on a real cluster
(verified on kind v0.27.0 / Kubernetes v1.32.2, single node).

| Manifest | Expected suggestion | Expected outcome after approval |
| --- | --- | --- |
| `01-image-typo.yaml` | `ImagePullFailure` / `fix_image` | Deployment patched to the approved image, `Resolved` after rollout |
| `02-crashloop.yaml` | `CrashLoopBackOff` / `investigate` | No automated change |
| `03-oom.yaml` | `OOMKilled` / `investigate` | No automated change (`increase_memory` has no executor yet) |
| `04-missing-secret.yaml` | `CreateContainerConfigError` / `investigate` | `Failed`, workload untouched |
| `05-bare-pod-typo.yaml` | `ImagePullFailure` / `fix_image` | `Failed`: not owned by a Deployment, Pod untouched |
| `06-healthy.yaml` | none | — |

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

Known issue: the crash-loop container currently produces two suggestions (one for
the first `Error` exit, one for `CrashLoopBackOff`) because the fault fingerprint
includes the observed reason. Workload-level fingerprinting will merge them.

Clean up with `kubectl delete -f chaos/` or `kind delete cluster --name aiops`.
