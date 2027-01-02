#!/usr/bin/env bash
# grant-admin.sh - grant or withdraw the portal administrator role.
#
# Usage: scripts/grant-admin.sh [--print] [--remove] [--user NAME]... [--group NAME]...
#
#   --user NAME   an OpenShift user (repeatable)
#   --group NAME  an OpenShift group (repeatable)
#   --remove      withdraw the role from these users and groups instead
#   --print       print the oc commands and run nothing (no cluster access)
#
# The users and groups become (or with --remove stop being) subjects of one
# ClusterRoleBinding, opengpuaas-admins, to the ClusterRole opengpuaas-admin
# (docs/install.md, "Portal administrators"). Subjects already in the
# binding are kept; adding a subject twice or removing an absent one changes
# nothing. When the last subject goes, oc deletes the binding (one left
# without subjects would grant nothing either).
#
# Names starting with system: are refused: they would grant the role to
# service accounts or to every authenticated user, not to people.
#
# The changes go through "oc adm policy add-cluster-role-to-user/-group" and
# "remove-cluster-role-from-user/-group" with --rolebinding-name: each reads
# the binding and writes it back with its resource version, so a concurrent
# change makes it fail instead of losing subjects, and a binding of that name
# to another role is refused. "oc label" then marks the binding as part of
# the portal. Other ClusterRoleBindings to opengpuaas-admin are never changed; the
# script lists them at the end.
#
# Takes oc from $OC, else from PATH. Needs a login that may write
# ClusterRoleBindings (a cluster administrator). Exits non-zero on any
# failure.

set -u

binding=opengpuaas-admins
role=opengpuaas-admin
part_of=app.kubernetes.io/part-of=opengpuaas
OC="${OC:-oc}"

usage() {
  echo "usage: $0 [--print] [--remove] [--user NAME]... [--group NAME]..." >&2
  exit 2
}

print_only=0
remove=0
users=()
groups=()
while [ $# -gt 0 ]; do
  case "$1" in
    --print) print_only=1; shift ;;
    --remove) remove=1; shift ;;
    --user | --group)
      [ $# -ge 2 ] || usage
      if [ "$1" = --user ]; then users+=("$2"); else groups+=("$2"); fi
      shift 2
      ;;
    -h | --help) usage ;;
    *) echo "unknown argument: $1" >&2; usage ;;
  esac
done
if [ "${#users[@]}" -eq 0 ] && [ "${#groups[@]}" -eq 0 ]; then
  echo "give at least one --user or --group" >&2
  usage
fi

# check_name <user|group> <name>: refuse names that are not one person or
# group of people.
bad=0
check_name() {
  what="$1"
  name="$2"
  case "$name" in
    "")
      echo "refused: empty $what name" >&2; bad=1; return ;;
    system:authenticated | system:authenticated:oauth | system:unauthenticated)
      echo "refused: $what '$name' is every (or every unauthenticated) user of the cluster" >&2; bad=1; return ;;
    system:serviceaccounts | system:serviceaccounts:*)
      echo "refused: $what '$name' is a set of service accounts" >&2; bad=1; return ;;
    system:serviceaccount:*)
      echo "refused: $what '$name' is a service account" >&2; bad=1; return ;;
    system:*)
      echo "refused: $what '$name' starts with system:, which is reserved for the cluster's own identities" >&2; bad=1; return ;;
    -*)
      echo "refused: $what '$name' starts with -" >&2; bad=1; return ;;
    *[[:space:]]* | *[[:cntrl:]]* | */* | *%*)
      echo "refused: $what '$name' holds a space, a control character, / or %" >&2; bad=1; return ;;
  esac
}
for u in ${users[@]+"${users[@]}"}; do check_name user "$u"; done
for g in ${groups[@]+"${groups[@]}"}; do check_name group "$g"; done
[ "$bad" -eq 0 ] || exit 2

# Print a command with its arguments quoted for the shell.
show() {
  printf '+'
  printf ' %q' "$@"
  printf '%s\n' "${note:-}"
}
note=""
subjects_query='{.roleRef.kind}/{.roleRef.name}{"\n"}{range .subjects[*]}{.kind}{"|"}{.name}{"\n"}{end}'
others_query='{range .items[?(@.roleRef.name=="'"$role"'")]}{.metadata.name}{":"}{range .subjects[*]}{" "}{.kind}{"/"}{.name}{end}{"\n"}{end}'

if [ "$remove" -eq 1 ]; then
  verb=remove
  # shellcheck disable=SC2100 # a literal oc subcommand name; the hyphens are not arithmetic
  user_cmd=remove-cluster-role-from-user
  # shellcheck disable=SC2100 # same: a literal oc subcommand name
  group_cmd=remove-cluster-role-from-group
  cond="only if it is a subject of $binding"
else
  verb=add
  user_cmd=add-cluster-role-to-user
  group_cmd=add-cluster-role-to-group
  cond="only if it is not yet a subject"
fi

if [ "$print_only" -eq 1 ]; then
  printf "+ %s get clusterrolebinding %s --ignore-not-found -o 'jsonpath=%s'   (read the binding's role and subjects)
" "$OC" "$binding" "$subjects_query"
  for u in ${users[@]+"${users[@]}"}; do
    note="   ($cond)"
    show "$OC" adm policy "$user_cmd" "$role" "$u" "--rolebinding-name=$binding"
  done
  for g in ${groups[@]+"${groups[@]}"}; do
    note="   ($cond)"
    show "$OC" adm policy "$group_cmd" "$role" "$g" "--rolebinding-name=$binding"
  done
  if [ "$remove" -eq 0 ]; then
    note=""
    show "$OC" label clusterrolebinding "$binding" "$part_of" --overwrite
  fi
  printf "+ %s get clusterrolebindings -o 'jsonpath=%s'   (list every binding to %s)
" "$OC" "$others_query" "$role"
  exit 0
fi

command -v "$OC" >/dev/null 2>&1 || { echo "oc not found (set OC or add oc to PATH)" >&2; exit 1; }

# read_binding: sets exists, ref and current (lines "Kind|name").
read_binding() {
  out="$("$OC" get clusterrolebinding "$binding" --ignore-not-found -o "jsonpath=$subjects_query")" ||
    { echo "could not read ClusterRoleBinding $binding" >&2; exit 1; }
  out="$(printf '%s' "$out" | tr -d '\r')"
  if [ -z "$out" ]; then
    exists=0; ref=""; current=""
  else
    exists=1
    ref="$(printf '%s\n' "$out" | head -n 1)"
    current="$(printf '%s\n' "$out" | tail -n +2)"
  fi
}
has_subject() { printf '%s\n' "$current" | grep -qxF "$1|$2"; }

read_binding
if [ "$exists" -eq 1 ] && [ "$ref" != "ClusterRole/$role" ]; then
  echo "ClusterRoleBinding $binding exists but refers to $ref, not ClusterRole/$role; refusing to change it" >&2
  exit 1
fi

# apply_one <User|Group> <name> <oc adm policy subcommand>
changed=0
apply_one() {
  kind="$1"; name="$2"; cmd="$3"
  if [ "$remove" -eq 1 ]; then
    if [ "$exists" -eq 0 ] || ! has_subject "$kind" "$name"; then
      echo "$kind $name is not a subject of $binding: nothing to remove"
      return
    fi
  elif has_subject "$kind" "$name"; then
    echo "$kind $name is already a subject of $binding: kept"
    return
  fi
  show "$OC" adm policy "$cmd" "$role" "$name" "--rolebinding-name=$binding"
  "$OC" adm policy "$cmd" "$role" "$name" "--rolebinding-name=$binding" >/dev/null ||
    { echo "could not $verb $kind $name" >&2; exit 1; }
  changed=1
  if [ "$remove" -eq 1 ]; then
    echo "removed $kind $name from $binding"
  else
    echo "added $kind $name to $binding"
  fi
}
for u in ${users[@]+"${users[@]}"}; do apply_one User "$u" "$user_cmd"; done
for g in ${groups[@]+"${groups[@]}"}; do apply_one Group "$g" "$group_cmd"; done

if [ "$remove" -eq 0 ]; then
  show "$OC" label clusterrolebinding "$binding" "$part_of" --overwrite
  "$OC" label clusterrolebinding "$binding" "$part_of" --overwrite >/dev/null ||
    { echo "could not label ClusterRoleBinding $binding" >&2; exit 1; }
fi

read_binding
if [ "$exists" -eq 0 ]; then
  echo "ClusterRoleBinding $binding: does not exist (no subject left)"
else
  echo "ClusterRoleBinding $binding -> $ref, subjects:"
  if [ -z "$current" ]; then
    echo "  (none)"
  else
    printf '%s\n' "$current" | sed 's/^\([^|]*\)|/  \1 /'
  fi
fi
[ "$changed" -eq 1 ] || echo "nothing changed"

if all_admins="$("$OC" get clusterrolebindings -o "jsonpath=$others_query" 2>/dev/null)"; then
  others="$(printf '%s\n' "$all_admins" | tr -d '\r' | grep -v "^$binding:" || true)"
else
  others=""
  echo "WARNING: could not list ClusterRoleBindings: other bindings to $role, if any, are not shown and may still grant it" >&2
fi
if [ -n "$others" ]; then
  echo "Other ClusterRoleBindings to $role (not managed by this script; they still grant the role):"
  printf '%s\n' "$others" | sed 's/^/  /'
fi
exit 0
