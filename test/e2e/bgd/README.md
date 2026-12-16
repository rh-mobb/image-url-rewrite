# bgd functional test (Argo CD)

Checks that an Argo CD-deployed app is rewritten. Requires OpenShift GitOps
(default `openshift-gitops` instance) and the webhook deployed with the
`quay-mirror` rule from `deploy/configmap.yaml`.

```sh
oc create -f 00-namespace.yaml   # create, not apply; see comment in the file
oc apply -f 10-imagestream.yaml
oc -n bgd wait istag/bgd:1.0.0 --for=jsonpath='{.image.metadata.name}' --timeout=120s
oc apply -f 20-application.yaml
oc -n bgd get pods -l app=bgd -o jsonpath='{.items[*].spec.containers[0].image}'
# expect: image-registry.openshift-image-registry.svc:5000/bgd/bgd:1.0.0
```

Why `oc create`: the app's Git repo contains a Namespace manifest without the
`image-url-rewrite/enabled` label. Labels added with `oc apply` are recorded in
`last-applied-configuration`, so Argo CD's apply removes them before it creates
the Deployment, and the Pods are not rewritten. Labels added with `oc create`
or `oc label` are preserved, and Argo CD stays Synced. For real use, put the opt-in
label in the Namespace manifest in Git.

Clean up: `oc -n openshift-gitops delete application bgd-app && oc delete ns bgd`.
