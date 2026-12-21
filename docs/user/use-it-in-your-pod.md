# Use it in your pod

<!-- part 64 -->
## Use it in a pod

The reservation holds a claim, a Kubernetes `ResourceClaim` named `gpur-` and the reservation's name. Your pod gets the GPU by naming that claim.

1. Open [My reservations](/namespaces) and wait until the reservation shows Reserved.
2. Under "Use it in a pod", press **Copy**. The snippet holds your claim name.
3. Add the lines to your pod, or to the pod template of your Deployment or Job: the claim under `spec.resourceClaims`, and its name under the container's `resources.claims`.
4. Create the pod in the same namespace. It starts on the node of the GPU. `oc -n my-namespace get gpur` shows that node in its **Node** column; the portal's API gives it as `node` in `/api/v1/namespaces/<namespace>/assignments`, with each pod that uses the reservation. A user sees the node of his own reservations and, in `/api/v1/inventory`, of the cards of the pools open to his team; the Free GPUs page does not show nodes.

Complete examples, a notebook pod among them, are in [Examples that use your reservation](../user-guide.md#examples-that-use-your-reservation).

Pods may come and go: the GPU stays held for the whole reservation. Two pods that name the same claim share the same GPU. You cannot get a GPU any other way: a GPU `ResourceClaim` of your own, or a GPU asked for as a pod resource, is refused.

## Examples that use your reservation

Three ready-to-use pods for a reservation named `my-gpu` in `my-namespace`: a Jupyter notebook, a vLLM inference server and a Triton inference server. Each names the reservation's claim as the snippet does: under `spec.resourceClaims`, and by that entry's name under the container's `resources.claims`. Replace `my-gpu`, `my-namespace` and every value in `<...>`.

The images are not given: `<your-registry>` is the registry your cluster pulls from, which your administrator names. On a disconnected site an internet registry is not reachable, so the image must be mirrored there first. Pick an image built for a CUDA version no higher than the pool's: [Free GPUs](/inventory) shows it under each pool, as "Driver 580.65.6, CUDA 13.0.0". An image built for a newer CUDA may fail to run on the pool's driver.

The vLLM and Triton examples read their models from a `PersistentVolumeClaim` of your namespace, `my-models`, mounted at `/models`: on a disconnected site nothing is downloaded. Fill it once before: for example, run a pod without a GPU that mounts the claim and copy the model files into it with `oc cp`.

Each server listens inside the cluster only. To reach it from your machine, forward its port, for example `oc -n my-namespace port-forward pod/notebook 8888:8888`, then open `http://localhost:8888`. The notebook asks for a token: `oc -n my-namespace logs notebook` prints it.

A Jupyter notebook on port 8888. Reach it with `oc -n my-namespace port-forward pod/notebook 8888:8888`, as above:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: notebook
  namespace: my-namespace
spec:
  resourceClaims:
    - name: gpu
      resourceClaimName: gpur-my-gpu
  containers:
    - name: notebook
      image: <your-registry>/<jupyter-notebook-image>:<tag>
      ports:
        - containerPort: 8888
      resources:
        claims:
          - name: gpu
```

A vLLM server with its OpenAI-compatible API on port 8000. Reach it with `oc -n my-namespace port-forward pod/vllm 8000:8000`; `http://localhost:8000/v1/models` lists the model it serves:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: vllm
  namespace: my-namespace
spec:
  resourceClaims:
    - name: gpu
      resourceClaimName: gpur-my-gpu
  containers:
    - name: vllm
      image: <your-registry>/<vllm-openai-image>:<tag>
      args: ["--model", "/models/<model-directory>", "--port", "8000"]
      ports:
        - containerPort: 8000
      resources:
        claims:
          - name: gpu
      volumeMounts:
        - name: models
          mountPath: /models
  volumes:
    - name: models
      persistentVolumeClaim:
        claimName: my-models
```

A Triton server with HTTP on port 8000, gRPC on 8001 and metrics on 8002, serving the model repository in `/models`. Reach it with `oc -n my-namespace port-forward pod/triton 8000:8000`; `http://localhost:8000/v2/health/ready` answers 200 once the models are loaded:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: triton
  namespace: my-namespace
spec:
  resourceClaims:
    - name: gpu
      resourceClaimName: gpur-my-gpu
  containers:
    - name: triton
      image: <your-registry>/<tritonserver-image>:<tag>
      command: ["tritonserver", "--model-repository=/models"]
      ports:
        - containerPort: 8000
        - containerPort: 8001
        - containerPort: 8002
      resources:
        claims:
          - name: gpu
      volumeMounts:
        - name: models
          mountPath: /models
  volumes:
    - name: models
      persistentVolumeClaim:
        claimName: my-models
```

A slice holds part of a card's memory: pick a model that fits in the reserved size.
