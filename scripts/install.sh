#!/usr/bin/env bash
# install.sh - install DRA GPU Portal from a private overlay. Idempotent:
# running it again repairs what is missing and never resets a secret.
#
# Usage: scripts/install.sh [--print] <overlay dir> [route host]
#
#   --print      print the plain oc commands each step runs and run nothing
#                that changes the cluster (the overlay is still rendered
#                locally to read the namespace)
#   route host   use this host for the OAuth redirect and the public URL
#                instead of waiting for the Route's host
#
# Run scripts/preflight.sh first. Needs only oc, logged in as a cluster
# administrator (the install creates cluster-scoped objects).
#
# Steps:
#   1. oc apply -k <overlay>
#   2. create the two Secrets (session key, OAuth client secret) if missing
#   3. point the OAuthClient at the Route and give it the client secret
#   4. write the portal's public URL (https://<route host>) into the
#      ConfigMap dra-gpu-portal-portal-config and restart the portal
#   5. make sure the service CA issued the two serving certificates
#   6. wait for the three Deployments
#   7. print the portal URL and the administrator's next steps
#
# Secrets are generated here, passed to oc through a pipe or a private file
# (mode 0600, removed on exit) and never printed or put on a command line.

set -u

print_only=0
if [ "${1:-}" = "--print" ]; then
  print_only=1
  shift
fi
if [ $# -lt 1 ] || [ $# -gt 2 ] || [ ! -d "$1" ]; then
  echo "usage: $0 [--print] <overlay dir> [route host]" >&2
  exit 2
fi
overlay="$1"
host_arg="${2:-}"

if ! command -v oc >/dev/null 2>&1; then
  echo "oc not found in PATH" >&2
  exit 1
fi

step() { printf '\n== %s\n' "$1"; }
# Print the command, then run it unless --print was given.
run() {
  printf '+ %s\n' "$*"
  [ "$print_only" -eq 1 ] && return 0
  "$@"
}
# Print text only, for commands that cannot go through run().
show() { printf '+ %s\n' "$1"; }

rendered="$(oc kustomize "$overlay")" || { echo "overlay does not build" >&2; exit 1; }
ns="$(printf '%s\n' "$rendered" | awk '/^kind: Namespace$/ {k=1; next} k && /^  name:/ {print $2; exit}')"
if [ -z "$ns" ]; then
  echo "no Namespace in the rendered output" >&2
  exit 1
fi

session_secret_name=dra-gpu-portal-portal-session
client_secret_name=dra-gpu-portal-portal-oauth-client
config_name=dra-gpu-portal-portal-config
patchfile=""
cleanup() { [ -n "$patchfile" ] && rm -f "$patchfile"; }
trap cleanup EXIT

# ---------------------------------------------------------------- step 1
step "1. Apply the overlay (namespace, CRD, RBAC, policies, controller, portal)"
# One pass is enough: oc applies the Namespace before the objects in it, and
# this overlay has been applied in one pass many times on the development
# cluster. The order that matters is on uninstall (see uninstall.sh).
run oc apply -k "$overlay" || { echo "apply failed" >&2; exit 1; }

# ---------------------------------------------------------------- step 2
step "2. Create the two Secrets if they do not exist"
if [ "$print_only" -eq 0 ] && oc -n "$ns" get secret "$session_secret_name" >/dev/null 2>&1; then
  echo "Secret $session_secret_name exists, left as it is"
else
  show "head -c 24 /dev/urandom | base64 | tr -d '\\n' | oc -n $ns create secret generic $session_secret_name --from-file=session_secret=/dev/stdin"
  if [ "$print_only" -eq 0 ]; then
    head -c 24 /dev/urandom | base64 | tr -d '\n' |
      oc -n "$ns" create secret generic "$session_secret_name" --from-file=session_secret=/dev/stdin >/dev/null ||
      { echo "could not create $session_secret_name" >&2; exit 1; }
  fi
fi
if [ "$print_only" -eq 0 ] && oc -n "$ns" get secret "$client_secret_name" >/dev/null 2>&1; then
  echo "Secret $client_secret_name exists, left as it is"
else
  show "secret=\"\$(head -c 32 /dev/urandom | base64 | tr -d '/+=\\n')\""
  show "printf '%s' \"\$secret\" | oc -n $ns create secret generic $client_secret_name --from-file=client_secret=/dev/stdin"
  if [ "$print_only" -eq 0 ]; then
    new_secret="$(head -c 32 /dev/urandom | base64 | tr -d '/+=\n')"
    printf '%s' "$new_secret" |
      oc -n "$ns" create secret generic "$client_secret_name" --from-file=client_secret=/dev/stdin >/dev/null ||
      { echo "could not create $client_secret_name" >&2; exit 1; }
    new_secret=""
  fi
fi

# ---------------------------------------------------------------- step 3
step "3. Point the OAuthClient at the Route"
host="$host_arg"
if [ -z "$host" ]; then
  show "oc -n $ns get route dra-gpu-portal -o jsonpath='{.spec.host}'   (wait up to 60 s)"
  if [ "$print_only" -eq 0 ]; then
    i=0
    while [ "$i" -lt 30 ]; do
      host="$(oc -n "$ns" get route dra-gpu-portal -o jsonpath='{.spec.host}' 2>/dev/null)"
      [ -n "$host" ] && break
      i=$((i + 1))
      sleep 2
    done
    if [ -z "$host" ]; then
      echo "the Route has no host after 60 s; pass the host as the second argument" >&2
      exit 1
    fi
  else
    host="<route host>"
  fi
fi
if [ "$print_only" -eq 0 ]; then
  case "$host" in
    *[!A-Za-z0-9.-]* | "") echo "invalid route host" >&2; exit 1 ;;
  esac
fi
show "patch=\"\$(umask 077; mktemp)\""
show "printf '{\"secret\":\"%s\",\"redirectURIs\":[\"https://%s/oauth/callback\"]}' \"\$secret\" \"$host\" > \"\$patch\""
show "oc patch oauthclient dra-gpu-portal --type=merge --patch-file=\"\$patch\"; rm -f \"\$patch\""
if [ "$print_only" -eq 0 ]; then
  # The secret is read back from the Secret, so a second run keeps the value
  # the proxy already uses.
  secret="$(oc -n "$ns" get secret "$client_secret_name" -o jsonpath='{.data.client_secret}' | base64 -d)"
  [ -n "$secret" ] || { echo "client secret is empty" >&2; exit 1; }
  patchfile="$(umask 077; mktemp)" || exit 1
  printf '{"secret":"%s","redirectURIs":["https://%s/oauth/callback"]}' "$secret" "$host" > "$patchfile"
  secret=""
  oc patch oauthclient dra-gpu-portal --type=merge --patch-file="$patchfile" ||
    { echo "could not patch the OAuthClient" >&2; exit 1; }
  rm -f "$patchfile"
  patchfile=""
fi

# ---------------------------------------------------------------- step 4
step "4. Tell the portal its public URL"
# The portal accepts a write only from the origin of its Route; it never
# takes that origin from the request. The ConfigMap is not part of the
# overlay, so applying the overlay again keeps this value. The portal reads
# it at start, hence the restart (step 6 waits for it).
public_url="https://$host"
show "oc -n $ns create configmap $config_name --from-literal=publicURL=$public_url --dry-run=client -o yaml | oc -n $ns apply -f -"
if [ "$print_only" -eq 0 ]; then
  oc -n "$ns" create configmap "$config_name" --from-literal=publicURL="$public_url" --dry-run=client -o yaml |
    oc -n "$ns" apply -f - || { echo "could not write the ConfigMap $config_name" >&2; exit 1; }
fi
run oc -n "$ns" rollout restart deployment/dra-gpu-portal-portal ||
  { echo "could not restart the portal" >&2; exit 1; }

# ---------------------------------------------------------------- step 5
step "5. Serving certificates"
# The service CA writes each Secret from the annotation on its Service. It is
# never deleted here. If a Secret with that name is owned by another Service,
# the service CA records an error annotation on the Service and gives up
# after a few attempts; clearing the annotations makes it try again.
certs="dra-gpu-portal:dra-gpu-portal-proxy-tls dra-gpu-portal-portal:dra-gpu-portal-portal-tls"
show "oc -n $ns get secret dra-gpu-portal-proxy-tls dra-gpu-portal-portal-tls   (wait up to 30 s)"
show "oc -n $ns get service <name> -o jsonpath='{.metadata.annotations}'   (look for serving-cert-generation-error)"
show "oc -n $ns annotate service <name> service.beta.openshift.io/serving-cert-generation-error- service.beta.openshift.io/serving-cert-generation-error-num-"
missing=""
check_certs() {
  missing=""
  for pair in $certs; do
    sec="${pair#*:}"
    oc -n "$ns" get secret "$sec" >/dev/null 2>&1 || missing="$missing $sec"
  done
}
wait_certs() {
  i=0
  while [ "$i" -lt 15 ]; do
    check_certs
    [ -z "$missing" ] && return 0
    i=$((i + 1))
    sleep 2
  done
  return 1
}
if [ "$print_only" -eq 0 ] && ! wait_certs; then
  echo "missing serving certificate Secrets:$missing"
  for pair in $certs; do
    svc="${pair%%:*}"
    sec="${pair#*:}"
    case "$missing" in *" $sec"*) ;; *) continue ;; esac
    err="$(oc -n "$ns" get service "$svc" -o go-template='{{index .metadata.annotations "service.beta.openshift.io/serving-cert-generation-error"}}' 2>/dev/null)"
    if [ -n "$err" ] && [ "$err" != "<no value>" ]; then
      echo "service $svc: $err"
      oc -n "$ns" annotate service "$svc" \
        service.beta.openshift.io/serving-cert-generation-error- \
        service.beta.openshift.io/serving-cert-generation-error-num- >/dev/null
      echo "cleared the error annotations on $svc so the service CA retries"
    fi
  done
  wait_certs || echo "still missing:$missing (the rollout below may time out)" >&2
fi

# ---------------------------------------------------------------- step 6
step "6. Wait for the Deployments"
failed=0
for d in dra-gpu-portal-controller dra-gpu-portal-portal dra-gpu-portal-proxy; do
  if ! run oc -n "$ns" rollout status "deployment/$d" --timeout=180s; then
    failed=1
    echo "Deployment $d did not become ready. Pods:"
    oc -n "$ns" get pods 2>&1
    echo "Last log lines (lines mentioning secret or token are hidden):"
    oc -n "$ns" logs "deployment/$d" --all-containers --tail=30 2>&1 |
      sed -E '/(secret|token)/I s/.*/[line hidden]/'
  fi
done
[ "$failed" -eq 0 ] || { echo "install finished with failed Deployments" >&2; exit 1; }

# ---------------------------------------------------------------- step 7
step "7. Done"
echo "Portal URL: https://$host/"
cat <<EON

Next steps for the cluster administrator:
  1. Grant the portal administrator role to people or groups:
       oc adm policy add-cluster-role-to-user gaas-admin <user>
       oc adm policy add-cluster-role-to-group gaas-admin <group>
  2. Opt in each namespace whose users may request GPUs, with the label key
     set in your overlay (gaas/enabled unless you changed it):
       oc label namespace <namespace> gaas/enabled=true
EON
