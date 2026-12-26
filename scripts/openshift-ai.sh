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

# Live objects as "Kind/name|part-of|component|managed-by|targets|bound". The
# targets are for the two cluster-scoped kinds that say which install they
# serve: the namespace of each webhook's service, or of each subject. A target
# that names no namespace is there too, in brackets, which no namespace can
# have: (url), without the address, (no-namespace), or the kind of a subject,
# (Group). Bound is the role, or the policy, that a binding binds, as Kind/name.
# shellcheck disable=SC2016 # a Go template, no shell variable
oa_template='{{range .items}}{{.kind}}/{{.metadata.name}}|{{with .metadata.labels}}{{index . "app.kubernetes.io/part-of"}}|{{index . "app.kubernetes.io/component"}}|{{index . "app.kubernetes.io/managed-by"}}{{else}}||{{end}}|{{range .webhooks}}{{with .clientConfig.service}}{{if .namespace}}{{.namespace}}{{else}}(no-namespace){{end}}{{else}}(url){{end}} {{end}}{{range .subjects}}{{if .namespace}}{{.namespace}}{{else}}({{.kind}}){{end}} {{end}}|{{if .roleRef}}ClusterRole/{{.roleRef.name}}{{end}}{{if eq .kind "ValidatingAdmissionPolicyBinding"}}ValidatingAdmissionPolicy/{{.spec.policyName}}{{end}}{{"\n"}}{{end}}'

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
     print $1 "|" $2 "|" $3 "|" $4 "|" t "|" $6}')"
}

# oa_judge NAMESPACE: after oa_look, whose each object is, for an install in
# this namespace, as "verdict|Kind/name|targets|bound": the one place that
# decides (the operator's is judge, internal/operator; one table holds both to
# the same answers, internal/openshiftai/removaltest/removal.txt). The labels
# say who made it, the targets and what it binds who depends on what.
#   ours      both labels, and nothing but this namespace, or no target
#   foreign   not the labels, and it needs nothing of ours
#   operator  the operator's
#   other     the labels, for another namespace, and nothing that stops: another
#             install's
#   mixed     this namespace and something else, in one object or, with one of
#             another namespace, in several
#   unclear   a target without a namespace, or the labels and it binds
#             something of another name than its own
#   here      not the labels, but it serves this namespace
#   bound     not the labels, but it binds a role or a policy that is ours
#   fence     not the labels, but it narrows the controller's right, which is
#             ours: the removal has to close it before that right goes
oa_judge() {
  printf '%s\n' "$oa_live" | awk -F'|' -v ns="$1" -v right="$oa_right" '
    $1 == "" {next}
    {
      n = split($5, s, " "); here = 0; other = 0; unclear = 0
      for (i = 1; i <= n; i++) {
        if (s[i] == ns) here = 1
        else if (s[i] ~ /^\(/) unclear = 1
        else other = 1
      }
      own = $1; sub(/^[^\/]*\//, "", own)
      to = $6; sub(/^[^\/]*\//, "", to)
      rebound = $6 != "" && to != own
      ours = $2 == "opengpuaas" && $3 == "openshift-ai"
      if (here && (other || unclear)) v = "mixed"
      else if (unclear || (ours && rebound)) v = "unclear"
      else if (ours && other) v = "other"
      else if ($4 == "opengpuaas-operator") v = "operator"
      else if (ours) v = "ours"
      else if (here) v = "here"
      else v = "foreign"
      name[++rows] = $1; targets[rows] = $5; bound[rows] = $6; verdict[rows] = v; serves[rows] = here
      if (here) anyhere = 1
      if (v == "other") anyother = 1
      if (v == "unclear") anyunclear = 1
      if (v == "ours") goes[$1] = 1
    }
    END {
      another = anyother && !anyhere && !anyunclear
      for (i = 1; i <= rows; i++) {
        v = verdict[i]
        if (v == "other" && !another) v = anyhere ? "mixed" : "unclear"
        else if (anyother && serves[i]) v = "mixed"
        else if (v == "foreign" && bound[i] in goes && !another) v = "bound"
        else if (v == "foreign" && name[i] ~ /\/controller-restrictions-profiles$/ && right in goes) v = "fence"
        print v "|" name[i] "|" targets[i] "|" bound[i]
      }
    }'
}

# oa_withdraw NAMESPACE: take the reservations' hardware profiles out of
# OpenShift AI: one that it still offers once the helper is gone starts
# workloads without a GPU, in silence. The controller is told by the switch,
# but may not have read it yet, and an old one may still run: so the policy
# that narrows its right is closed too (mayOffer, the variable of index 3), and
# oa_none_offered asks until the API server refuses an offer.
oa_withdraw() {
  printf '+ oc -n %s patch configmap opengpuaas-policy-params --type merge -p {"data":{"openShiftAIProfiles":"false"}}\n' "$1"
  if ! oa_answer="$(oc -n "$1" patch configmap opengpuaas-policy-params --type merge -p '{"data":{"openShiftAIProfiles":"false"}}' 2>&1 </dev/null)"; then
    case "$oa_answer" in
      *"(NotFound)"*) ;; # it went with the namespace, and the controller too
      *) echo "could not switch the hardware profiles off: $oa_answer" >&2; return 1 ;;
    esac
  fi
  oa_close='[{"op":"test","path":"/spec/variables/3/name","value":"mayOffer"},{"op":"replace","path":"/spec/variables/3/expression","value":"false"}]'
  printf '+ oc patch validatingadmissionpolicy controller-restrictions-profiles --type json -p %s\n' "$oa_close"
  oc patch validatingadmissionpolicy controller-restrictions-profiles --type json -p "$oa_close" </dev/null ||
    { echo "could not close the policy controller-restrictions-profiles, so the controller could still offer a hardware profile: run install.sh with the overlay that has the option, then this again" >&2; return 1; }
  oa_none_offered "$1"
}

# oa_unnamed: the hardware profiles that a reservation owns and OpenShift AI
# offers, one namespace/name on each line: by the owner, as the product's label
# may be gone.
oa_unnamed() {
  # shellcheck disable=SC2016 # a Go template, no shell variable
  if ! oa_lost="$(oc get hardwareprofiles.infrastructure.opendatahub.io -A -o go-template='{{range .items}}{{$ours := false}}{{range .metadata.ownerReferences}}{{if and .controller (eq .kind "GPUReservation")}}{{$ours = true}}{{end}}{{end}}{{$off := ""}}{{with .metadata.annotations}}{{with index . "opendatahub.io/disabled"}}{{$off = .}}{{end}}{{end}}{{if and $ours (ne $off "true")}}{{.metadata.namespace}}/{{.metadata.name}}{{"\n"}}{{end}}{{end}}' 2>&1 </dev/null)"; then
    case "$oa_lost" in
      *"have a resource type"* | *"could not find the requested resource"*) return 0 ;; # the kind is gone
      *) echo "could not read the hardware profiles: $oa_lost" >&2; return 1 ;;
    esac
  fi
  printf '%s\n' "$oa_lost" | tr -d '\r'
}

# oa_offers NAMESPACE: what still speaks against "OpenShift AI offers no
# hardware profile of a reservation, and none can be offered", into oa_left;
# empty when it holds. First whether the API server refuses an offer already,
# by a dry run of the profile that the policy knows by its name; whatever is
# offered was then written before, and the look at the reservations, which name
# their profile until it is disabled, and at the profiles finds it.
oa_offers() {
  oa_left=""
  if oa_answer="$(printf '%s' '{"apiVersion":"infrastructure.opendatahub.io/v1","kind":"HardwareProfile","metadata":{"name":"opengpuaas-switch-probe"},"spec":{"identifiers":[{"displayName":"CPU","identifier":"cpu","resourceType":"CPU","minCount":1,"defaultCount":1}]}}' |
    oc -n default create --dry-run=server -f - 2>&1)"; then
    oa_left="the API server does not refuse new offers of hardware profiles yet"
    return 0
  fi
  oa_refused="OpenShift AI or the API server refused the question whether a hardware profile can still be offered, so nobody can tell: $oa_answer"
  case "$oa_answer" in
    *"are switched off: none may be offered"*) ;;
    *"calling webhook"*) echo "$oa_refused" >&2; return 1 ;; # whatever that one answered
    # OpenShift AI is gone, and every profile with it: as a client says that
    # reads the kinds anew, and one that remembers them.
    *"no matches for kind"* | *"could not find the requested resource"*) ;;
    *) echo "$oa_refused" >&2; return 1 ;;
  esac
  # shellcheck disable=SC2016 # a Go template, no shell variable
  oa_named="$(oc get gpureservations.opengpuaas.io -A -o go-template='{{range .items}}{{with .status}}{{with .openshiftAIProfile}}{{.}}{{"\n"}}{{end}}{{end}}{{end}}' </dev/null)" ||
    { echo "could not read the reservations" >&2; return 1; }
  if [ -n "$oa_named" ]; then
    oa_left="$(printf '%s\n' "$oa_named" | grep -c .) hardware profile(s) of reservations are still offered: the controller disables them, so check that it runs (oc -n $1 logs deployment/opengpuaas-controller; the condition OpenShiftAIReady of the reservations)"
    return 0
  fi
  oa_names_left="$(oa_unnamed)" || return 1
  [ -z "$oa_names_left" ] || oa_left="OpenShift AI offers hardware profiles that no reservation names any more ($(printf '%s\n' "$oa_names_left" | tr '\n' ' ' | sed 's/ $//')): set the annotation opendatahub.io/disabled=\"true\" on them"
}

# oa_none_offered NAMESPACE: wait until oa_offers finds nothing, up to two
# minutes; then nothing more may be removed.
oa_none_offered() {
  echo "Waiting until OpenShift AI offers no hardware profile of a reservation any more, up to 2 minutes."
  oa_i=0
  while :; do
    oa_offers "$1" || return 1
    [ -n "$oa_left" ] || return 0
    oa_i=$((oa_i + 1))
    [ "$oa_i" -lt 24 ] || { echo "$oa_left, then run this again" >&2; return 1; }
    sleep 5
  done
}

# oa_taken NAMESPACE: after oa_look, the objects that an install of the
# option in this namespace would take over: all that are not its own
# (oa_judge). Nothing when the names are free or this install's own.
oa_taken() {
  oa_judge "$1" | awk -F'|' '
    $1 == "ours" {next}
    $1 == "operator" {print $2 " (the operator installed it: OpenGPUaaS, spec.openshiftAI.enabled)"; next}
    $1 == "foreign" || $1 == "here" || $1 == "bound" || $1 == "fence" {print $2 " (without the labels of the option)"; next}
    $3 == "" {print $2 " (it binds " $4 ")"; next}
    {print $2 " (it serves " $3 ($4 == "" ? "" : ", and binds " $4) ")"}' | tr '\n' ';' | sed 's/;$//; s/;/; /g'
}

# oa_find NAMESPACE: what oa_remove may delete, into oa_ours: this install's
# own (oa_judge). Somebody else's, and another install's, are named and left
# in place, so a cluster that never had the option loses nothing. It fails,
# and nothing is removed, when somebody else depends on what would go, when an
# object that would stay depends on it, or when neither can be told; every
# object that holds is named. install.sh asks before its first write.
oa_find() {
  oa_ns="$1" oa_ours=""
  oa_look "$oa_ns" || return 1
  [ -n "$oa_live" ] || { echo "The OpenShift AI option is not installed."; return 0; }
  oa_verdicts="$(oa_judge "$oa_ns")"
  # The objects of one verdict with their targets and, when it is unclear, what
  # they bind.
  oa_said() { printf '%s\n' "$oa_verdicts" | awk -F'|' -v v="$1" '
    $1 == v {what = $3; if (v == "unclear" && $4 != "") what = what (what == "" ? "" : ", ") "binds " $4
      list = list (list == "" ? "" : ", ") $2 " (" what ")"}
    END {print list}'; }
  oa_stop=0
  oa_mixed="$(oa_said mixed)"
  if [ -n "$oa_mixed" ]; then
    echo "ERROR: objects of the OpenShift AI option serve the namespace $oa_ns and something else: $oa_mixed. Check who made them, then delete, or correct, what is not of this install" >&2
    oa_stop=1
  fi
  oa_unclear="$(oa_said unclear)"
  if [ -n "$oa_unclear" ]; then
    echo "ERROR: it cannot be told whose these objects with names of the OpenShift AI option are, and whether they call or serve the namespace $oa_ns: $oa_unclear. Check who made them, then delete, or correct, them" >&2
    oa_stop=1
  fi
  oa_other="$(printf '%s\n' "$oa_verdicts" | awk -F'|' '$1 == "other" {split($3, s, " "); print s[1]; exit}')"
  if [ -n "$oa_other" ]; then
    echo "WARNING: the OpenShift AI option on this cluster serves the namespace $oa_other, not $oa_ns: left in place" >&2
    return 0
  fi
  oa_relabel="check who made it, then delete it or label it app.kubernetes.io/part-of=opengpuaas and app.kubernetes.io/component=openshift-ai"
  while IFS='|' read -r oa_verdict oa_o _ oa_bound; do
    case "$oa_verdict" in
      mixed | unclear) ;; # said above
      ours) oa_ours="$oa_ours $oa_o" ;;
      foreign) echo "WARNING: $oa_o has a name of the OpenShift AI option but not its labels: somebody else's, left in place" >&2 ;;
      operator) echo "ERROR: $oa_o was installed by the operator: turn the option off there (OpenGPUaaS, spec.openshiftAI.enabled)" >&2; oa_stop=1 ;;
      here) echo "ERROR: $oa_o serves the namespace $oa_ns, without the product's labels: $oa_relabel" >&2; oa_stop=1 ;;
      bound) echo "ERROR: $oa_o binds $oa_bound, which goes with the OpenShift AI option, and does not carry the product's labels: $oa_relabel" >&2; oa_stop=1 ;;
      fence) echo "ERROR: $oa_o narrows the controller's right on the hardware profiles, has to be closed before that right goes, and does not carry the product's labels: check who changed it, then label it app.kubernetes.io/part-of=opengpuaas and app.kubernetes.io/component=openshift-ai" >&2; oa_stop=1 ;;
      *) echo "ERROR: $oa_o: it cannot be told whose it is" >&2; oa_stop=1 ;;
    esac
  done <<EOO
$oa_verdicts
EOO
  # The policy that the removal closes first (oa_withdraw), deleted by hand:
  # while the controller has its right, nothing else keeps it from offering a
  # profile after the last look.
  # Without that right nobody disables a profile that is still offered, and
  # without the helper it starts workloads without their GPU, in silence.
  case " $oa_ours " in
  "  ") ;;
  *" $oa_right "*)
    for oa_o in ValidatingAdmissionPolicy/controller-restrictions-profiles ValidatingAdmissionPolicyBinding/controller-restrictions-profiles; do
      case "$oa_live" in *"$oa_o|"*) continue ;; esac
      echo "ERROR: $oa_o is missing, so nothing keeps the controller from offering a hardware profile during the removal: run install.sh with the overlay that has the option, then this again; or, when the controller no longer runs, delete $oa_right and run this again" >&2
      oa_stop=1
    done ;;
  *)
    oa_names_left="$(oa_unnamed)" || oa_stop=1
    if [ -n "$oa_names_left" ]; then
      echo "ERROR: $oa_right is missing, and OpenShift AI still offers hardware profiles of reservations ($(printf '%s\n' "$oa_names_left" | tr '\n' ' ' | sed 's/ $//')), which the controller can no longer take out: set the annotation opendatahub.io/disabled=\"true\" on them, then run this again" >&2
      oa_stop=1
    fi ;;
  esac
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
# policy that narrows it. Between the first two it looks for profiles again:
# an API server of several may have learned of the closed policy later than the
# one that was asked, and with its right the controller still takes back what
# that one let through. The labels are read once, just before; the deletion is
# by name.
oa_remove() {
  oa_find "$1" || return 1
  # Without its right the controller offers no profile, and oa_find saw none
  # that is still offered. With it, the policy is there and ours to
  # close (oa_find).
  oa_controller=no
  case " $oa_ours " in *" $oa_right "*) oa_controller=yes ;; esac
  [ "$oa_controller" = no ] || oa_withdraw "$oa_ns" ||
    { echo "nothing of the OpenShift AI option was removed" >&2; return 1; }
  for oa_step in MutatingWebhookConfiguration ClusterRoleBinding ValidatingAdmissionPolicyBinding ""; do
    if [ "$oa_step" = ClusterRoleBinding ] && [ "$oa_controller" = yes ]; then
      oa_none_offered "$oa_ns" || { echo "of the OpenShift AI option only the webhook configuration was removed" >&2; return 1; }
    fi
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
