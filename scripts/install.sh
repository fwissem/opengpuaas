#!/usr/bin/env bash
# install.sh - install DRA GPU Portal from a private overlay. Idempotent:
# running it again repairs what is missing and never resets a secret.
#
# Usage: scripts/install.sh [--print] [--admin-user NAME]... [--admin-group NAME]...
#                           <overlay dir> [route host]
#
#   --print             print the plain oc commands each step runs and run
#                       nothing that changes the cluster (the overlay is
#                       still rendered locally to read the namespace)
#   --admin-user NAME   make this user a portal administrator (repeatable)
#   --admin-group NAME  make this group's members portal administrators
#                       (repeatable)
#   route host          the host the Route carries (spec.host), when it is
#                       known beforehand, instead of reading it from the Route;
#                       it must be the Route's host either way
#
# Run scripts/preflight.sh first. Needs only oc, logged in as a cluster
# administrator (the install creates cluster-scoped objects).
#
# Steps:
#   1. in two passes: first the overlay's ValidatingAdmissionPolicies alone,
#      without their bindings, then a wait of up to 60 s for the API
#      server's type check of each, stopping with nothing bound when an
#      expression does not compile (a bound policy that fails closed would
#      deny every pod or namespace write it matches, cluster-wide); then
#      oc apply -k <overlay>, and label the namespace
#      openshift.io/cluster-monitoring=true so that the platform Prometheus
#      scrapes the controller and the portal (idempotent)
#   2. bind the given administrators to the ClusterRole gaas-admin with
#      scripts/grant-admin.sh (ClusterRoleBinding dra-gpu-portal-admins)
#   3. create the two Secrets (session key, OAuth client secret) if missing
#   4. wait until a router admitted the Route for its host, failing when a
#      router refuses it (another Route claimed the host first) or when a
#      router that admitted it lets Routes of other namespaces claim the
#      host (IngressController routeAdmission.namespaceOwnership other than
#      Strict), and then clearing the OAuthClient's redirect URIs; otherwise
#      point the OAuthClient at the Route and give it the client secret
#   5. write the portal's public URL (https://<route host>) into the
#      ConfigMap dra-gpu-portal-portal-config and restart the portal
#   6. make sure the service CA issued the four serving certificates
#   7. wait for the three Deployments
#   8. print the portal URL and the next steps, and a WARNING when no
#      ClusterRoleBinding grants gaas-admin to anyone
#
# Secrets are generated here, passed to oc through a pipe or a private file
# (mode 0600, removed on exit) and never printed or put on a command line.

set -u

usage() {
  echo "usage: $0 [--print] [--admin-user NAME]... [--admin-group NAME]... <overlay dir> [route host]" >&2
  exit 2
}
print_only=0
admin_args=()
while [ $# -gt 0 ]; do
  case "$1" in
    --print) print_only=1; shift ;;
    --admin-user | --admin-group)
      [ $# -ge 2 ] || usage
      admin_args+=("--${1#--admin-}" "$2")
      shift 2
      ;;
    --) shift; break ;;
    -*) echo "unknown option: $1" >&2; usage ;;
    *) break ;;
  esac
done
if [ $# -lt 1 ] || [ $# -gt 2 ] || [ ! -d "$1" ]; then
  usage
fi
overlay="$1"
host_arg="${2:-}"

if ! command -v oc >/dev/null 2>&1; then
  echo "oc not found in PATH" >&2
  exit 1
fi

grant_admin="$(dirname "$0")/grant-admin.sh"
[ -f "$grant_admin" ] || { echo "$grant_admin not found" >&2; exit 1; }
# Check the administrator names before anything changes (--print reads
# nothing from the cluster).
if [ "${#admin_args[@]}" -gt 0 ]; then
  OC=oc bash "$grant_admin" --print "${admin_args[@]}" >/dev/null || exit 2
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
# Pass 1: the ValidatingAdmissionPolicies alone, no binding and nothing else.
# Several policies match every pod write (or every namespace write) in the
# cluster with failurePolicy Fail, and their settings are CEL literals the
# overlay patches. The API server refuses an expression that does not parse
# or whose literals do not type-check, but checks the expressions against the
# schema of the matched kinds only after storing the policy, asynchronously
# (status.typeChecking.expressionWarnings): once bound, such a policy denies
# every request it matches, system pods included. So the policies are applied
# first, unbound and harmless, and the bindings only once the API server has
# type-checked the current generation of each without a warning. On an
# upgrade the bindings already exist; the check still stops before anything
# else changes and says what to undo.
# Prints the ValidatingAdmissionPolicy documents of the rendered overlay
# (with -n: their names only).
policy_docs() {
  printf '%s\n' "$rendered" | tr -d '\r' | awk -v names="${1:-}" '
    function flush() {
      if (keep) { if (names == "-n") print name; else printf "---\n%s", doc }
      doc = ""; keep = 0; meta = 0; name = ""
    }
    /^---$/ { flush(); next }
    {
      doc = doc $0 "\n"
      if ($0 == "kind: ValidatingAdmissionPolicy") keep = 1
      if ($0 == "metadata:") { meta = 1; next }
      if (meta && name == "" && /^  name: /) name = $2
      if (/^[^ ]/) meta = 0
    }
    END { flush() }'
}
policies="$(policy_docs -n)"
[ -n "$policies" ] || { echo "no ValidatingAdmissionPolicy in the rendered output" >&2; exit 1; }
show "oc kustomize $overlay | <only the ValidatingAdmissionPolicy documents> | oc apply -f -   (pass 1: the policies, no binding)"
printf '%s\n' "$policies" | sed 's/^/    /'
if [ "$print_only" -eq 0 ]; then
  policy_docs | oc apply -f - ||
    { echo "the API server refused a policy (above: an expression that does not parse, or a literal of the wrong type); no binding was applied and nothing else was changed. Fix the overlay and run again." >&2; exit 1; }
fi
# One line per policy: generation|observedGeneration|typeChecking. The type
# check is done for the current generation when the two numbers agree and
# typeChecking is present (an earlier generation's result does not count).
tc_query='{.metadata.generation}{"|"}{.status.observedGeneration}{"|"}{.status.typeChecking}'
warn_query='{range .status.typeChecking.expressionWarnings[*]}{.fieldRef}{": "}{.warning}{"\n"}{end}'
show "oc get validatingadmissionpolicy <name> -o 'jsonpath=$tc_query'   (each policy; wait up to 60 s for observedGeneration = generation and typeChecking present)"
show "oc get validatingadmissionpolicy <name> -o 'jsonpath=$warn_query'   (stop, binding nothing, if any policy has an expression warning)"
if [ "$print_only" -eq 0 ]; then
  pending="$policies"
  broken=""
  i=0
  while [ -n "$pending" ] && [ "$i" -lt 30 ]; do
    still=""
    for p in $pending; do
      line="$( (oc get validatingadmissionpolicy "$p" -o "jsonpath=$tc_query" 2>/dev/null || true) | tr -d '\r' | head -n 1)"
      gen="${line%%|*}"
      rest="${line#*|}"
      obs="${rest%%|*}"
      tc="${rest#*|}"
      if [ -n "$gen" ] && [ "$gen" = "$obs" ] && [ -n "$tc" ] && [ "$line" != "$rest" ]; then
        case "$tc" in *expressionWarnings*) broken="$broken $p" ;; esac
      else
        still="$still $p"
      fi
    done
    pending="$still"
    [ -n "$pending" ] || break
    i=$((i + 1))
    sleep 2
  done
  if [ -n "$broken" ]; then
    for p in $broken; do
      echo "ValidatingAdmissionPolicy $p: an expression does not compile:" >&2
      oc get validatingadmissionpolicy "$p" -o "jsonpath=$warn_query" 2>&1 | tr -d '\r' | sed 's/^/    /' >&2
      bound="$(oc get validatingadmissionpolicybindings -o "jsonpath={range .items[?(@.spec.policyName==\"$p\")]}{.metadata.name}{\" \"}{end}" 2>/dev/null | tr -d '\r')"
      bound="${bound% }"
      if [ -n "$bound" ]; then
        echo "    It is ALREADY BOUND from an earlier install ($bound): it denies every request it matches now. Apply the previous overlay again, or delete the binding (oc delete validatingadmissionpolicybinding $bound), at once." >&2
      fi
    done
    echo "Most likely a literal patched in the overlay has the wrong type for the field it is compared with (a list where a string is expected, or the reverse: pools and other lists are [\"a\", \"b\"], an identity, an image or a label key is \"...\"), or a patch replaced the wrong variable (they are addressed by index). No binding was applied and nothing else was changed. Fix the policy's variables in $overlay (docs/install.md, \"The private overlay\"), check with: oc get validatingadmissionpolicy <name> -o jsonpath='{.status.typeChecking}', and run again." >&2
    exit 1
  fi
  if [ -n "$pending" ]; then
    echo "the API server did not type-check these policies within 60 s:$pending. No binding was applied and nothing else was changed: a policy is not bound before its type check is known (oc get validatingadmissionpolicy <name> -o yaml shows status.observedGeneration and status.typeChecking). Run again." >&2
    exit 1
  fi
  echo "the API server type-checked the $(printf '%s\n' "$policies" | wc -l | tr -d ' ') policies without warnings"
fi
# Pass 2: the whole overlay, policies again (unchanged), their bindings and
# the rest. oc applies the Namespace before the objects in it, and this
# overlay has been applied in one pass many times on the development
# cluster. The order that matters is on uninstall (see uninstall.sh).
run oc apply -k "$overlay" || { echo "apply failed" >&2; exit 1; }
# The platform Prometheus (openshift-monitoring) reads the ServiceMonitors of
# deploy/base/monitoring only in namespaces with this label. The overlay's
# Namespace carries it too; labelling again covers a namespace that was
# created beforehand, and --overwrite makes it idempotent.
run oc label namespace "$ns" openshift.io/cluster-monitoring=true --overwrite ||
  { echo "could not label namespace $ns for the platform monitoring" >&2; exit 1; }

# ---------------------------------------------------------------- step 2
step "2. Portal administrators (ClusterRole gaas-admin)"
# The overlay ships the role but binds it to nobody. grant-admin.sh adds the
# given users and groups to the ClusterRoleBinding dra-gpu-portal-admins and
# keeps the subjects already there.
if [ "${#admin_args[@]}" -gt 0 ]; then
  if [ "$print_only" -eq 1 ]; then
    show "OC=oc bash $grant_admin ${admin_args[*]}"
    OC=oc bash "$grant_admin" --print "${admin_args[@]}" | sed 's/^/  /'
  else
    OC=oc bash "$grant_admin" "${admin_args[@]}" ||
      { echo "could not grant the portal administrator role" >&2; exit 1; }
  fi
else
  echo "No --admin-user or --admin-group given: no administrator is granted here."
fi

# ---------------------------------------------------------------- step 3
step "3. Create the two Secrets if they do not exist"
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

# ---------------------------------------------------------------- step 4
step "4. Point the OAuthClient at the Route, once a router admitted it"
host="$host_arg"
route_host=""
# Called whenever this step refuses: an OAuthClient left with an earlier
# redirect URI would keep sending authorization codes to a host this Route
# may no longer hold.
withdraw_redirect() {
  if ! oc_err="$(oc get oauthclient dra-gpu-portal -o name 2>&1 >/dev/null)"; then
    # Not found: no redirect URI to clear. Any other failure (no right, the
    # API server unreachable) leaves whatever redirect URI it holds.
    case "$oc_err" in
      *NotFound* | *"not found"*) ;;
      *) echo "warning: cannot read the OAuthClient dra-gpu-portal, so its redirect URIs were not cleared: check it and clear them by hand (oc patch oauthclient dra-gpu-portal --type=merge -p '{\"redirectURIs\":[]}')" >&2 ;;
    esac
    return 0
  fi
  printf '+ %s\n' "oc patch oauthclient dra-gpu-portal --type=merge -p '{\"redirectURIs\":[]}'"
  oc patch oauthclient dra-gpu-portal --type=merge -p '{"redirectURIs":[]}' >/dev/null ||
    echo "could not clear the redirect URIs of the OAuthClient dra-gpu-portal: clear them by hand" >&2
}
show "oc -n $ns get route dra-gpu-portal -o jsonpath='{.spec.host}'   (wait up to 60 s)"
if [ "$print_only" -eq 0 ]; then
  i=0
  while [ "$i" -lt 30 ]; do
    route_host="$(oc -n "$ns" get route dra-gpu-portal -o jsonpath='{.spec.host}' 2>/dev/null)"
    [ -n "$route_host" ] && break
    i=$((i + 1))
    sleep 2
  done
  if [ -z "$route_host" ]; then
    echo "the Route has no host after 60 s" >&2
    withdraw_redirect
    exit 1
  fi
  if [ -n "$host" ] && [ "$host" != "$route_host" ]; then
    echo "the Route's host is $route_host, not $host: set the host in the overlay (the Route's spec.host) and run again" >&2
    exit 1
  fi
  host="$route_host"
  case "$host" in
    *[!A-Za-z0-9.-]* | "") echo "invalid route host" >&2; exit 1 ;;
  esac
else
  [ -n "$host" ] || host="<route host>"
fi
# The redirect URI and the public URL are written only for a host a router
# admitted this Route for. On OpenShift the oldest claim of a host wins: if
# another Route claimed it first, the router refuses this one
# (HostAlreadyClaimed) and sends the host's traffic, OAuth redirects
# included, to that other Route. One line per router: name|host|status|reason.
admission_query='{range .status.ingress[*]}{.routerName}{"|"}{.host}{"|"}{range .conditions[?(@.type=="Admitted")]}{.status}{"|"}{.reason}{end}{"\n"}{end}'
show "oc -n $ns get route dra-gpu-portal -o 'jsonpath=$admission_query'   (wait up to 60 s for Admitted=True on host $host; stop if a router refuses it)"
admission=pending
refusal=""
admitted_routers=""
check_admission() {
  admission=pending
  refusal=""
  admitted=0
  admitted_routers=""
  # A failed read (API server busy, a moment without a connection) is no
  # answer: the loop below keeps waiting.
  lines="$( (oc -n "$ns" get route dra-gpu-portal -o "jsonpath=$admission_query" 2>/dev/null || true) | tr -d '\r')"
  while IFS='|' read -r router h st reason; do
    [ "$h" = "$host" ] || continue
    case "$st" in
      True) admitted=1; admitted_routers="$admitted_routers $router" ;;
      False) refusal="router ${router:-(unnamed)}: ${reason:-NotAdmitted}" ;;
    esac
  done <<EOA
$lines
EOA
  if [ -n "$refusal" ]; then
    admission=refused
  elif [ "$admitted" -eq 1 ]; then
    admission=admitted
  fi
}
# Every router that admitted the Route must keep a host to the namespace
# that claimed it first (spec.routeAdmission.namespaceOwnership unset or
# Strict on its IngressController): with InterNamespaceAllowed a Route of
# another namespace may claim a longer path under the same host, such as
# /oauth/callback, and receive the OAuth redirects.
show "oc -n openshift-ingress-operator get ingresscontroller <router> -o jsonpath='{.spec.routeAdmission.namespaceOwnership}'   (for each router that admitted the Route: empty or Strict)"
ownership_refusal=""
check_ownership() {
  ownership_refusal=""
  for router in $admitted_routers; do
    if ! own="$(oc -n openshift-ingress-operator get ingresscontroller "$router" -o jsonpath='{.spec.routeAdmission.namespaceOwnership}' 2>/dev/null)"; then
      ownership_refusal="cannot read the IngressController openshift-ingress-operator/$router of the router that admitted the Route"
      return
    fi
    own="$(printf '%s' "$own" | tr -d '\r')"
    case "$own" in
      "" | Strict) ;;
      *) ownership_refusal="the IngressController openshift-ingress-operator/$router sets spec.routeAdmission.namespaceOwnership=$own: a Route of another namespace may claim a path under $host such as /oauth/callback"; return ;;
    esac
  done
}
if [ "$print_only" -eq 0 ]; then
  i=0
  while [ "$i" -lt 30 ]; do
    check_admission
    [ "$admission" = pending ] || break
    i=$((i + 1))
    sleep 2
  done
  case "$admission" in
    admitted)
      check_ownership
      if [ -n "$ownership_refusal" ]; then
        echo "the Route is admitted for $host, but $ownership_refusal." >&2
        withdraw_redirect
        echo "No redirect URI was written to the OAuthClient. Set namespaceOwnership to Strict on that IngressController, or serve the portal through a router that has it (docs/install.md, \"The private overlay\"), and run again." >&2
        exit 1
      fi
      echo "the router admitted the Route for $host (route admission Strict:$admitted_routers)"
      ;;
    refused)
      echo "the Route is not admitted for $host ($refusal): another Route most likely claimed this host first." >&2
      withdraw_redirect
      echo "No redirect URI was written to the OAuthClient. Choose a host nobody has claimed (docs/install.md, \"The private overlay\"), set it in the overlay and run again." >&2
      oc -n "$ns" get route dra-gpu-portal -o jsonpath='{range .status.ingress[*]}{range .conditions[*]}{.message}{"\n"}{end}{end}' >&2 2>/dev/null
      exit 1
      ;;
    *)
      echo "no router admitted the Route for $host within 60 s" >&2
      withdraw_redirect
      echo "No redirect URI was written to the OAuthClient (oc -n $ns describe route dra-gpu-portal)" >&2
      exit 1
      ;;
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

# ---------------------------------------------------------------- step 5
step "5. Tell the portal its public URL"
# The portal accepts a write only from the origin of its Route; it never
# takes that origin from the request. The ConfigMap is not part of the
# overlay, so applying the overlay again keeps this value. The portal reads
# it at start, hence the restart (step 7 waits for it).
public_url="https://$host"
show "oc -n $ns create configmap $config_name --from-literal=publicURL=$public_url --dry-run=client -o yaml | oc -n $ns apply -f -"
if [ "$print_only" -eq 0 ]; then
  oc -n "$ns" create configmap "$config_name" --from-literal=publicURL="$public_url" --dry-run=client -o yaml |
    oc -n "$ns" apply -f - || { echo "could not write the ConfigMap $config_name" >&2; exit 1; }
fi
run oc -n "$ns" rollout restart deployment/dra-gpu-portal-portal ||
  { echo "could not restart the portal" >&2; exit 1; }

# ---------------------------------------------------------------- step 6
step "6. Serving certificates"
# The service CA writes each Secret from the annotation on its Service. It is
# never deleted here. If a Secret with that name is owned by another Service,
# the service CA records an error annotation on the Service and gives up
# after a few attempts; clearing the annotations makes it try again.
certs="dra-gpu-portal:dra-gpu-portal-proxy-tls dra-gpu-portal-portal:dra-gpu-portal-portal-tls"
certs="$certs dra-gpu-portal-controller-metrics:dra-gpu-portal-controller-metrics-tls"
certs="$certs dra-gpu-portal-portal-metrics:dra-gpu-portal-portal-metrics-tls"
show "oc -n $ns get secret dra-gpu-portal-proxy-tls dra-gpu-portal-portal-tls dra-gpu-portal-controller-metrics-tls dra-gpu-portal-portal-metrics-tls   (wait up to 30 s)"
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

# ---------------------------------------------------------------- step 7
step "7. Wait for the Deployments"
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

# ---------------------------------------------------------------- step 8
step "8. Done"
echo "Portal URL: https://$host/"
cat <<EON

Next steps for the cluster administrator:
  1. Add or remove portal administrators at any time:
       scripts/grant-admin.sh --user <user> --group <group>
       scripts/grant-admin.sh --remove --user <user>
  2. Opt in each namespace whose users may request GPUs, with the label key
     set in your overlay (gaas/enabled unless you changed it):
       oc label namespace <namespace> gaas/enabled=true
  3. Metrics: the platform Prometheus scrapes the controller and the portal
     within a few minutes; check in the console (Observe, Targets) or with
       up{namespace="$ns"}
EON

# The WARNING when no ClusterRoleBinding to gaas-admin (dra-gpu-portal-admins
# or one made by hand) has a subject.
admin_query='{range .items[?(@.roleRef.name=="gaas-admin")]}{.metadata.name}{":"}{range .subjects[*]}{" "}{.kind}{"/"}{.name}{end}{"\n"}{end}'
no_admin_warning() {
  cat <<EOW

WARNING ================================================================
WARNING  No portal administrator: nobody can use the Admin view.
WARNING  Run scripts/grant-admin.sh --user <name> (or --group <name>).
WARNING ================================================================
EOW
}
echo
show "oc get clusterrolebindings -o 'jsonpath=$admin_query'   (does a binding to gaas-admin have a subject?)"
if [ "$print_only" -eq 0 ]; then
  if grants="$(oc get clusterrolebindings -o "jsonpath=$admin_query")"; then
    holders="$(printf '%s\n' "$grants" | tr -d '\r' | awk 'NF > 1')"
    if [ -n "$holders" ]; then
      echo "Portal administrators (ClusterRoleBindings to gaas-admin):"
      printf '%s\n' "$holders" | sed 's/^/  /'
    else
      no_admin_warning
    fi
  else
    echo "WARNING: could not list the ClusterRoleBindings to check for a portal administrator." >&2
  fi
elif [ "${#admin_args[@]}" -eq 0 ]; then
  echo "(no administrator given: the install prints this WARNING unless that finds a subject)"
  no_admin_warning
fi
