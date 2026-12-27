#!/usr/bin/env bash
# Topic files are authoritative. Numbered parts keep the original reading
# order and duplicate-heading anchors in the printable, complete guides.
set -euo pipefail
out=internal/portal/ui/docs
for group in user admin; do
    title="User guide"
    if [[ $group == admin ]]; then title="Administrator guide"; fi
    mkdir -p "$out/$group"
    for copy in "$out/$group"/*.md; do
        [[ ! -f $copy || -f docs/$group/${copy##*/} ]] || { echo "Orphaned embedded guide: $copy" >&2; exit 1; }
    done
    awk -v title="$title" -v group="$group" '
        FNR == 1 { part=0; if ($0 !~ /^# .+/) exit 1; next }
        FNR == 2 && !NF { next }
        /^<!-- part [0-9]+( tight)? -->$/ {
            part=$3+0
            if (part in parts || part < 1) exit 1
            parts[part]=""
            tight[part]=($4=="tight")
            if (part>last) last=part
            next
        }
        !part {exit 1}
        {
            gsub(/\]\(\.\.\//, "](")
            gsub("\\]\\(" group "-guide[.]md#", "](#")
            parts[part]=parts[part] $0 "\n"
        }
        END {
            print "# " title "\n"
            for(i=1;i<=last;i++) if(i in parts) {
                if (previous && !tight[i] && parts[previous] !~ /\n\n$/) print ""
                printf "%s",parts[i]
                previous=i
            }
        }
    ' docs/"$group"/*.md > "$out/$group-guide.md"
    cp "$out/$group-guide.md" docs/
    cp docs/"$group"/*.md "$out/$group/"
done
