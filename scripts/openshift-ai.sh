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
# without the address, (no-namespace), or the kind of a subject, (Group).
# shellcheck disable=SC2016 # a Go template, no shell variable
oa_template='{{range .items}}{{.kind}}/{{.metadata.name}}|{{with .metadata.labels}}{{index . "app.kubernetes.io/part-of"}}|{{index . "app.kubernetes.io/component"}}|{{index . "app.kubernetes.io/managed-by"}}{{else}}||{{end}}|{{range .webhooks}}{{with .clientConfig.service}}{{if .namespace}}{{.namespace}}{{else}}(no-namespace){{end}}{{else}}(url){{end}} {{end}}{{range .subjects}}{{if .namespace}}{{.namespace}}{{else}}({{.kind}}){{end}} {{end}}{{"\n"}}{{end}}'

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

# oa_taken NAMESPACE: after oa_look, the objects that an install of the
# option in this namespace would take over: somebody else's, the operator's,
# another namespace's. Nothing when the names are free or this install's own.
oa_taken() {
  printf '%s\n' "$oa_live" | awk -F'|' -v ns="$1" '
    $1 == "" {next}
    {n = split($5, s, " "); elsewhere = 0; for (i = 1; i <= n; i++) if (s[i] != ns) elsewhere = 1}
    $4 =="opengpuaas-operator" {print $1 " (the operator installed it: OpenGPUaaS, spec.openshiftAI.enabled)"; next}
    $2 != "opengpuaas" || $3 != "openshift-ai" {print $1 " (without the labels of the option)"; next}
    elsewhere {print $1 " (it serves " $5 ")"}' | tr '\n' ';' | sed 's/;$//; s/;/; /g'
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

# oa_find NAMESPACE: what oa_remove may delete, into oa_ours: only what is
# there, carries the product's labels, is not the operator's, and serves this
# namespace; the rest is named and left in place, so a cluster that never had
# the option loses nothing. It fails when an object that serves this namespace
# is not ours to delete, and, whatever the labels, when the objects serve this
# namespace and another one, together or one by one: to delete them would break
# the other, to leave them would break with this one. It also fails when a
# target names no namespace, a URL for one: that may be this install's helper,
# and nobody can tell. install.sh asks before its first write.
oa_find() {
  oa_ns="$1" oa_ours=""
  oa_look "$oa_ns" || return 1
  [ -n "$oa_live" ] || { echo "The OpenShift AI option is not installed."; return 0; }
  oa_mixed="$(printf '%s\n' "$oa_live" | awk -F'|' -v ns="$oa_ns" '
    {n = split($5, s, " "); h = 0; e = 0; for (i = 1; i <= n; i++) if (s[i] == ns) h = 1; else e = 1}
    h {here = 1}
    e && (h || $2 == "opengpuaas") {elsewhere = 1}
    h || e {list = list (list == "" ? "" : ", ") $1 " (" $5 ")"}
    END {if (here && elsewhere) print list}')"
  if [ -n "$oa_mixed" ]; then
    echo "ERROR: objects of the OpenShift AI option serve the namespace $oa_ns and something else: $oa_mixed. Check who made them, then delete, or correct, what is not of this install; nothing of the OpenShift AI option was removed" >&2
    return 1
  fi
  oa_unclear="$(printf '%s\n' "$oa_live" | awk -F'|' '$5 ~ /\(/ {list = list (list == "" ? "" : ", ") $1 " " $5} END {print list}')"
  if [ -n "$oa_unclear" ]; then
    echo "ERROR: it cannot be told whose these objects with names of the OpenShift AI option are, and whether they call or serve the namespace $oa_ns: $oa_unclear. Check who made them, then delete, or correct, them; nothing of the OpenShift AI option was removed" >&2
    return 1
  fi
  # From here on an object serves this namespace alone, others, or none.
  oa_other="$(printf '%s\n' "$oa_live" | awk -F'|' -v ns="$oa_ns" '$2 == "opengpuaas" && $5 != "" && $5 != ns {split($5, s, " "); print s[1]; exit}')"
  if [ -n "$oa_other" ]; then
    echo "WARNING: the OpenShift AI option on this cluster serves the namespace $oa_other, not $oa_ns: left in place" >&2
    return 0
  fi
  oa_stop=0
  while IFS='|' read -r oa_o oa_part oa_component oa_manager oa_serves; do
    printf '%s\n' "$oa_objects" | grep -qxF "$oa_o" || continue
    if [ "$oa_manager" = opengpuaas-operator ]; then
      echo "ERROR: $oa_o was installed by the operator: turn the option off there (OpenGPUaaS, spec.openshiftAI.enabled)" >&2
      oa_stop=1
    elif [ "$oa_part" = opengpuaas ] && [ "$oa_component" = openshift-ai ]; then
      oa_ours="$oa_ours $oa_o"
    elif [ "$oa_serves" = "$oa_ns" ]; then
      echo "ERROR: $oa_o serves the namespace $oa_ns, without the product's labels: check who made it, then delete it or label it app.kubernetes.io/part-of=opengpuaas and app.kubernetes.io/component=openshift-ai" >&2
      oa_stop=1
    else
      echo "WARNING: $oa_o has a name of the OpenShift AI option but not its labels: somebody else's, left in place" >&2
    fi
  done <<EOO
$oa_live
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
