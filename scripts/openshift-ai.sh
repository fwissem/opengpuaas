# shellcheck shell=bash
# openshift-ai.sh - what install.sh, uninstall.sh and preflight.sh share about
# the OpenShift AI option (deploy/components/openshift-ai, decision 101).
# Sourced, never run. The component is the one list of the option's objects.

# oa_names TEXT: "Kind/name" of every document of rendered YAML.
oa_names() {
  printf '%s\n' "$1" | tr -d '\r' | awk '
    /^kind:/ {k = $2; m = 0; next}
    /^metadata:/ {m = 1; next}
    m && /^  name:/ {print k "/" $2; m = 0}'
}

# oa_load: the option's objects into oa_objects; fails when the component
# does not build.
oa_objects=""
oa_load() {
  oa_yaml="$(oc kustomize "$(dirname "${BASH_SOURCE[0]}")/../deploy/components/openshift-ai")" || return 1
  oa_objects="$(oa_names "$oa_yaml")"
  [ -n "$oa_objects" ]
}

# oa_state RENDERED: the option in a rendered overlay: "off", "on", or
# "partial <the objects that are missing>". One object is enough to not be
# off: bindings without the webhook refuse every workload of a reservation.
# The metrics objects may be left out, on a cluster without monitoring.
oa_state() {
  oa_have="$(oa_names "$1")"
  oa_n=0 oa_miss=""
  for oa_o in $oa_objects; do
    if printf '%s\n' "$oa_have" | grep -qxF "$oa_o"; then
      oa_n=$((oa_n + 1))
    else
      case "$oa_o" in ServiceMonitor/* | NetworkPolicy/*-metrics) ;; *) oa_miss="$oa_miss $oa_o" ;; esac
    fi
  done
  if [ "$oa_n" -eq 0 ]; then echo off
  elif [ -n "$oa_miss" ]; then echo "partial$oa_miss"
  else echo on; fi
}

# The controller's right on the reservations' hardware profiles (decision
# 102), bound last and unbound before the policy that narrows it.
oa_right="ClusterRoleBinding/opengpuaas-controller-openshift-ai"

# oa_docs MODE RENDERED: the documents that only take effect last, the
# option's webhook configuration, its policy bindings and the controller's
# right (MODE webhook, bindings, right), or every other document of the
# overlay (MODE rest). Without the right the controller offers no profile,
# whatever the parameters say.
oa_docs() {
  # shellcheck disable=SC2086 # a list of kind/name, split on purpose
  printf '%s\n' "$2" | tr -d '\r' | awk -v mode="$1" -v right="$oa_right" -v objects=" $(printf '%s ' $oa_objects)" '
    function flush(   i, what) {
      what = "rest"
      if (index(objects, " " kind "/" name " ") > 0) {
        if (kind == "ValidatingAdmissionPolicyBinding") what = "bindings"
        if (kind == "MutatingWebhookConfiguration") what = "webhook"
        if (kind "/" name == right) what = "right"
      }
      if (n > 0 && what == mode) { print "---"; for (i = 1; i <= n; i++) print line[i] }
      n = 0; kind = ""; name = ""; m = 0
    }
    /^---$/ {flush(); next}
    {line[++n] = $0}
    /^kind:/ {kind = $2; m = 0; next}
    /^metadata:/ {m = 1; next}
    m && name == "" && /^  name:/ {name = $2; m = 0}
    END {flush()}'
}

# Live objects as "Kind/name|part-of|component|managed-by|targets", the last
# for the two cluster-scoped kinds that say which install they serve: the
# namespace of each webhook's service, or of each subject. A target that names
# no namespace is there too, in brackets, which no namespace can have: (url),
# without the address, (no-namespace), or the kind of a subject, (Group). So is
# what a binding binds when it has not the binding's own name, as in all that
# we ship: (another-role), (another-policy).
# shellcheck disable=SC2016 # a Go template, no shell variable
oa_template='{{range .items}}{{.kind}}/{{.metadata.name}}|{{with .metadata.labels}}{{index . "app.kubernetes.io/part-of"}}|{{index . "app.kubernetes.io/component"}}|{{index . "app.kubernetes.io/managed-by"}}{{else}}||{{end}}|{{range .webhooks}}{{with .clientConfig.service}}{{if .namespace}}{{.namespace}}{{else}}(no-namespace){{end}}{{else}}(url){{end}} {{end}}{{range .subjects}}{{if .namespace}}{{.namespace}}{{else}}({{.kind}}){{end}} {{end}}{{if .roleRef}}{{if ne .roleRef.name .metadata.name}}(another-role) {{end}}{{end}}{{if eq .kind "ValidatingAdmissionPolicyBinding"}}{{if ne .spec.policyName .metadata.name}}(another-policy) {{end}}{{end}}{{"\n"}}{{end}}'

# oa_look NAMESPACE: the live objects with the option's names into oa_live,
# as oa_template prints them, each target once: an object with two webhooks,
# or two subjects, of one namespace serves that namespace.
oa_look() {
  oa_args="$(printf '%s\n' "$oa_objects" | grep -v '^ServiceMonitor/')"
  # shellcheck disable=SC2086 # a list of kind/name, split on purpose
  oa_live="$(oc -n "$1" get $oa_args --ignore-not-found -o go-template="$oa_template")" ||
    { echo "could not look for the objects of the OpenShift AI option" >&2; return 1; }
  # Apart: a cluster without the monitoring stack does not know the kind, the
  # one error that means "none". By its name, whatever its labels say.
  oa_monitor() { oc -n "$1" get servicemonitors.monitoring.coreos.com --field-selector metadata.name=opengpuaas-openshift-ai -o go-template="$oa_template"; }
  if oa_found="$(oa_monitor "$1" 2>/dev/null)"; then
    oa_live="$oa_live
$oa_found"
  else
    oa_error="$(oa_monitor "$1" 2>&1 >/dev/null)" || true
    case "$oa_error" in
      *"have a resource type"* | *"could not find the requested resource"*) ;;
      *) echo "could not look for the ServiceMonitor of the OpenShift AI option: ${oa_error:-try again}" >&2; return 1 ;;
    esac
  fi
  oa_live="$(printf '%s\n' "$oa_live" | tr -d '\r' | awk -F'|' '
    !/\// {next}
    {n = split($5, s, " "); t = ""; for (i = 1; i <= n; i++) if (index(" " t " ", " " s[i] " ") == 0) t = t (t == "" ? "" : " ") s[i]
     print $1 "|" $2 "|" $3 "|" $4 "|" t}')"
}

# oa_judge NAMESPACE: after oa_look, whose each object is, for an install in
# this namespace, as "verdict|Kind/name|targets": the one place that decides
# (the operator's is judge, internal/operator). The labels say who made it,
# the targets who depends on it.
#   ours      both labels, and nothing but this namespace, or no target
#   foreign   not the labels, and it needs nothing of ours
#   operator  the operator's
#   other     the labels, for another namespace: another install's
#   mixed     this namespace and something else, in one object or, with
#             another install's, in several
#   unclear   a target without a namespace, or a binding with our labels that
#             binds what is not ours
#   here      not the labels, but it serves this namespace
#   bound     not the labels, but it binds a role or a policy that is ours
oa_judge() {
  printf '%s\n' "$oa_live" | awk -F'|' -v ns="$1" '
    $1 == "" {next}
    {
      n = split($5, s, " "); here = 0; other = 0; unclear = 0; rebound = 0
      for (i = 1; i <= n; i++) {
        if (s[i] == ns) here = 1
        else if (s[i] ~ /^\(another-/) rebound = 1
        else if (s[i] ~ /^\(/) unclear = 1
        else other = 1
      }
      ours = $2 == "opengpuaas" && $3 == "openshift-ai"
      if (here && (other || unclear)) v = "mixed"
      else if (unclear || (ours && rebound)) v = "unclear"
      else if (ours && other) v = "other"
      else if ($4 == "opengpuaas-operator") v = "operator"
      else if (ours) v = "ours"
      else if (here) v = "here"
      else v = "foreign"
      name[++rows] = $1; targets[rows] = $5; verdict[rows] = v; serves[rows] = here
      if (here) anyhere = 1
      if (v == "other") anyother = 1
      if (v == "ours") mine[$1] = 1
      binds[rows] = ""
      if (!rebound && sub(/^ClusterRoleBinding\//, "ClusterRole/", $1)) binds[rows] = $1
      if (!rebound && sub(/^ValidatingAdmissionPolicyBinding\//, "ValidatingAdmissionPolicy/", $1)) binds[rows] = $1
    }
    END {
      for (i = 1; i <= rows; i++) {
        if (anyhere && anyother && (serves[i] || verdict[i] == "other")) verdict[i] = "mixed"
        if (verdict[i] == "foreign" && binds[i] in mine) verdict[i] = "bound"
        print verdict[i] "|" name[i] "|" targets[i]
      }
    }'
}

# oa_withdraw NAMESPACE: switch the reservations' hardware profiles off and
# wait until the controller has disabled the last one: a profile that
# OpenShift AI still offers once the helper is gone starts workloads without a
# GPU, in silence. A reservation names its profile in its status until it is
# disabled. Up to two minutes; then nothing may be removed.
oa_withdraw() {
  printf '+ oc -n %s patch configmap opengpuaas-policy-params --type merge -p {"data":{"openShiftAIProfiles":"false"}}\n' "$1"
  oc -n "$1" patch configmap opengpuaas-policy-params --type merge -p '{"data":{"openShiftAIProfiles":"false"}}' </dev/null ||
    { echo "could not switch the hardware profiles off" >&2; return 1; }
  echo "Waiting until OpenShift AI offers no hardware profile of a reservation any more, up to 2 minutes."
  oa_i=0
  while :; do
    sleep 5 # first of all: the controller reads the switch
    # shellcheck disable=SC2016 # a Go template, no shell variable
    oa_offered="$(oc get gpureservations.opengpuaas.io -A -o go-template='{{range .items}}{{with .status}}{{with .openshiftAIProfile}}{{.}}{{"\n"}}{{end}}{{end}}{{end}}' </dev/null)" ||
      { echo "could not read the reservations" >&2; return 1; }
    [ -n "$oa_offered" ] || return 0
    oa_i=$((oa_i + 1))
    if [ "$oa_i" -ge 24 ]; then
      echo "$(printf '%s\n' "$oa_offered" | grep -c .) hardware profile(s) of reservations are still offered: the controller disables them, so check that it runs (oc -n $1 logs deployment/opengpuaas-controller; the condition OpenShiftAIReady of the reservations), then run this again" >&2
      return 1
    fi
  done
}

# oa_taken NAMESPACE: after oa_look, the objects that an install of the
# option in this namespace would take over: all that are not its own
# (oa_judge). Nothing when the names are free or this install's own.
oa_taken() {
  oa_judge "$1" | awk -F'|' '
    $1 == "ours" {next}
    $1 == "operator" {print $2 " (the operator installed it: OpenGPUaaS, spec.openshiftAI.enabled)"; next}
    $1 == "foreign" || $1 == "here" || $1 == "bound" {print $2 " (without the labels of the option)"; next}
    {print $2 " (it serves " $3 ")"}' | tr '\n' ';' | sed 's/;$//; s/;/; /g'
}

# oa_find NAMESPACE: what oa_remove may delete, into oa_ours: this install's
# own (oa_judge). Somebody else's, and another install's, are named and left
# in place, so a cluster that never had the option loses nothing. It fails,
# and nothing is removed, when somebody else depends on what would go, when an
# object that would stay depends on it, or when neither can be told.
# install.sh asks before its first write.
oa_find() {
  oa_ns="$1" oa_ours=""
  oa_look "$oa_ns" || return 1
  [ -n "$oa_live" ] || { echo "The OpenShift AI option is not installed."; return 0; }
  oa_verdicts="$(oa_judge "$oa_ns")"
  # The objects of one verdict, with their targets.
  oa_said() { printf '%s\n' "$oa_verdicts" | awk -F'|' -v v="$1" '$1 == v {list = list (list == "" ? "" : ", ") $2 " (" $3 ")"} END {print list}'; }
  oa_mixed="$(oa_said mixed)"
  if [ -n "$oa_mixed" ]; then
    echo "ERROR: objects of the OpenShift AI option serve the namespace $oa_ns and something else: $oa_mixed. Check who made them, then delete, or correct, what is not of this install; nothing of the OpenShift AI option was removed" >&2
    return 1
  fi
  oa_unclear="$(oa_said unclear)"
  if [ -n "$oa_unclear" ]; then
    echo "ERROR: it cannot be told whose these objects with names of the OpenShift AI option are, and whether they call or serve the namespace $oa_ns: $oa_unclear. Check who made them, then delete, or correct, them; nothing of the OpenShift AI option was removed" >&2
    return 1
  fi
  oa_other="$(printf '%s\n' "$oa_verdicts" | awk -F'|' '$1 == "other" {split($3, s, " "); print s[1]; exit}')"
  if [ -n "$oa_other" ]; then
    echo "WARNING: the OpenShift AI option on this cluster serves the namespace $oa_other, not $oa_ns: left in place" >&2
    return 0
  fi
  oa_stop=0
  oa_relabel="check who made it, then delete it or label it app.kubernetes.io/part-of=opengpuaas and app.kubernetes.io/component=openshift-ai"
  while IFS='|' read -r oa_verdict oa_o _; do
    case "$oa_verdict" in
      ours) oa_ours="$oa_ours $oa_o" ;;
      foreign) echo "WARNING: $oa_o has a name of the OpenShift AI option but not its labels: somebody else's, left in place" >&2 ;;
      operator) echo "ERROR: $oa_o was installed by the operator: turn the option off there (OpenGPUaaS, spec.openshiftAI.enabled)" >&2; oa_stop=1 ;;
      here) echo "ERROR: $oa_o serves the namespace $oa_ns, without the product's labels: $oa_relabel" >&2; oa_stop=1 ;;
      bound) echo "ERROR: $oa_o binds the role, or the policy, of its name, which goes with the OpenShift AI option, without the product's labels: $oa_relabel" >&2; oa_stop=1 ;;
      *) echo "ERROR: $oa_o: it cannot be told whose it is" >&2; oa_stop=1 ;;
    esac
  done <<EOO
$oa_verdicts
EOO
  # Left in place, these would go on calling, or granting rights to, what
  # oa_remove deletes.
  [ "$oa_stop" -eq 0 ] || { echo "nothing of the OpenShift AI option was removed" >&2; return 1; }
}

# oa_remove NAMESPACE: delete what an install of the option left (oa_find),
# for an overlay without it and for an uninstall; nothing when one of the
# objects is not ours to delete. The hardware profiles first (oa_withdraw),
# then four steps, each only once the one before is done: the webhook
# configuration, the bindings of the rights, those of the policies, the rest,
# so that no policy asks for what no helper does and no right outlives the
# policy that narrows it. The labels are read once, just before; the deletion
# is by name.
oa_remove() {
  oa_find "$1" || return 1
  # Without its right the controller offers no profile (a removal that stopped
  # half way has withdrawn them).
  case " $oa_ours " in *" $oa_right "*)
    oa_withdraw "$oa_ns" || { echo "nothing of the OpenShift AI option was removed" >&2; return 1; } ;;
  esac
  for oa_step in MutatingWebhookConfiguration ClusterRoleBinding ValidatingAdmissionPolicyBinding ""; do
    for oa_o in $oa_ours; do
      case "$oa_o" in
        MutatingWebhookConfiguration/* | ClusterRoleBinding/* | ValidatingAdmissionPolicyBinding/*) [ "${oa_o%%/*}" = "$oa_step" ] || continue ;;
        *) [ -z "$oa_step" ] || continue ;;
      esac
      printf '+ oc -n %s delete %s --ignore-not-found\n' "$oa_ns" "$oa_o"
      oc -n "$oa_ns" delete "$oa_o" --ignore-not-found </dev/null ||
        { echo "could not delete $oa_o of the OpenShift AI option; what comes after it was not touched" >&2; return 1; }
    done
  done
}
