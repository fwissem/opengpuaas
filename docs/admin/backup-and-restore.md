# Backup and restore

<!-- part 602 -->
## Back up and restore the billing records

Each `GPUUsageRecord` object in the application namespace holds the times, the size, the team and the price of one reservation. These records alone give the same bills again. The files of **Usage and billing** are for your billing system: they cannot be restored. A backup of the cluster's etcd holds the records too, but restoring it takes the whole cluster back to that moment.

The commands need `oc` and bash. They use the application namespace `opengpuaas`. Run all commands of a part in the same folder.

### Save the records every day

What is not saved is lost: a daily backup loses at most a day of bills.

1. Make a new folder that only you can read. The files name teams, namespaces, reservations and nodes. They hold no password.

   ```sh
   umask 077 && mkdir billing-backup && cd billing-backup
   ```

2. As a portal administrator (`opengpuaas-admin`) or a cluster administrator, save the time, by the cluster's clock, then the records, the pools with the prices they charge, and the teams. Go on only when it says "SAVED", with the number of records you expect.

   ```sh
   oc auth whoami -o jsonpath='{.metadata.creationTimestamp}' > backup-time.txt && grep -q 'Z$' backup-time.txt &&
   oc get gpuusagerecords.opengpuaas.io -n opengpuaas -o yaml > billing-records.yaml &&
   oc get gpupools.opengpuaas.io -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.uid}{"\t"}{.spec}{"\t"}{.status}{"\n"}{end}' > pools.txt &&
   oc get gputeams.opengpuaas.io -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.uid}{"\t"}{.spec}{"\t"}{.status}{"\n"}{end}' > teams.txt &&
   sha256sum backup-time.txt billing-records.yaml pools.txt teams.txt > checksums.txt &&
   echo "SAVED: $(grep -c '^  kind: GPUUsageRecord$' billing-records.yaml) records"
   ```

3. As a cluster administrator, and again after each change of a setting or a namespace label:

   ```sh
   oc get configmap opengpuaas-policy-params -n opengpuaas -o yaml > settings.yaml &&
   oc get namespaces --show-labels > namespaces.txt &&
   sha256sum settings.yaml namespaces.txt > checksums-settings.txt && echo "SAVED"
   ```

   Keep your overlay or your `OpenGPUaaS` object too: the installation needs it.
4. Copy the folder off the cluster, and keep the two checksum files in another place too. Whoever changes a file changes the bills.
5. Each month, export the month that ended from **Usage and billing** and keep the file: it proves a restore. When **Usage and billing** shows a warning for the current month, export that month with the backup too: some hours that are set aside are charged again after a restore (step 11 below).

### Restore them

Only a cluster administrator can. These steps only add records that are missing. They never change, close or delete a record that is in the cluster, also not one that they added, so you can repeat them. When a step does not say what is written here, stop and find out why. One message is no fault: "no objects passed to create" means that the backup has no record that had ended. Go on with the next step.

1. On a new cluster, install the same version, in the same namespace, with the saved settings. **Do not set the team labels of the namespaces yet:** without them nobody can reserve a GPU while you restore.
2. Compare the two checksum files with the copies you keep in the other place. Then, in the folder of the backup, check that this is the right cluster, that the files are the saved ones and that the records file holds billing records only. It must say "FILE OK", with the number of records of the backup.

   ```sh
   oc whoami --show-server
   sha256sum -c checksums*.txt &&
   oc create --dry-run=client -f billing-records.yaml -o jsonpath='{.kind} {.metadata.namespace}{"\n"}' > kinds.txt && [ "$(sort -u kinds.txt)" = "GPUUsageRecord opengpuaas" ] && echo "FILE OK: $(grep -c . kinds.txt) records"
   ```

3. Compare the retention with the oldest month in the backup. No number before "months" means 13. The controller deletes a record that ended before the retention, counted from today: 10 minutes after it starts, then every day. If you still need older months, set a longer retention first.

   ```sh
   oc get configmap opengpuaas-policy-params -n opengpuaas -o jsonpath='{.data.billingRetentionMonths}{" months\n"}'
   oc create --dry-run=client -f billing-records.yaml -o jsonpath='{.metadata.labels.billing\.opengpuaas\.io/end-month}{"\n"}' | sort | head -n 1
   ```

4. Only when pools or teams are lost too, and then before anything else: the controller has made a lost pool again, open and without its price and quota. The script closes such a pool, puts its settings and the missing teams back, checks them, and opens the pool last. While a pool is closed its running reservations go on, and new requests are refused or wait. A pool or team that was not lost, or that somebody has changed since, is kept; "DIFFERENT" says that it is not as in the backup. A price counts again from the moment the script puts it back, while the pool is still closed; step 10 lists the hours without one. The discount of a lost team, too, counts again only from when the team is back: the script lists the periods without it.

   The prices come back in their own currency, whatever currency is set now, and also while the controller does not run. The script writes them where the controller keeps the prices it has applied (`status.appliedPricing`), which only a cluster administrator and the controller may do, and then the settings. It opens a pool only when it charges the same numbers, with the same factors of the service levels, in the same currency as at the backup.

   ```sh
   cat > restore-pools.sh <<'EOF'
   set -euo pipefail
   export LC_ALL=C
   P=gpupools.opengpuaas.io END=$(cat backup-time.txt) GIVEN=" $* "
   clock() { NOW=$(oc auth whoami -o jsonpath='{.metadata.creationTimestamp}' < /dev/null); }
   clock
   if [[ ! "$END" =~ ^20[0-9-]{8}T[0-9:]{8}Z$ || "$END" > "$NOW" ]]; then echo "STOPPED: the time of the backup, '$END', is wrong or later than now, '$NOW'"; exit 1; fi
   for arg in "$@"; do
     if [[ ! "$arg" =~ ^[a-z0-9.-]+=([A-Z]{3}|none)(:full)?$ ]]; then echo "STOPPED: '$arg' is not a pool with the currency of its prices, as gpu=EUR, or gpu=none for cost units"; exit 1; fi
   done
   # change <pool> <version read> <mark> <settings>: refused when the pool changed since it was read.
   change() { oc patch $P "$1" --type=merge -p "{\"metadata\":{\"resourceVersion\":\"$2\",\"annotations\":{\"opengpuaas.io/restore\":$3}},\"spec\":$4}" < /dev/null > /dev/null; }
   # saved <pool> <settings> <status> <output> [kind]: reads a pool or a team of the backup as oc reads one of the cluster.
   saved() { printf '{"apiVersion":"opengpuaas.io/v1alpha1","kind":"%s","metadata":{"name":"%s"},"spec":%s,"status":%s}\n' "${5:-GPUPool}" "$1" "$2" "$3" | oc create --dry-run=client -f - -o "$4"; }
   # The prices of a pool: P in its settings, A as the controller applied them, with their currency, S the same by the other clock.
   # A price has its two costs and the factors of the levels, as gold=1.5,free=0, or - for none.
   COSTS='{{or .costPerGBHour "none"}} {{or .costPerCardHour "none"}} {{range .levelFactors}}{{.level}}={{.factor}},{{else}}-{{end}}'
   SEEN='{{.effectiveFrom}} {{.from}} '"$COSTS"' {{if .currencyUnread}}?{{else}}{{or .currency "units"}}{{end}}{{"\n"}}'
   PRICES="go-template={{range .spec.pricing}}P {{.from}} $COSTS{{\"\\n\"}}{{end}}{{with .status}}{{range .appliedPricing}}A $SEEN{{end}}{{range \$k, \$v := .}}{{if eq \$k \"pricingByServerClock\"}}S{{\"\\n\"}}{{range \$v.applied}}S $SEEN{{end}}{{end}}{{end}}{{end}}"
   # plan <prices> <A or S> <currency>: what holds from now on, as the controller does it: "0 date numbers currency" for a price
   # that is over, 1 for the one in force, 2 for one to come. An applied price stays, unless it is still to come and the settings
   # say another number; one that is only in the settings counts from now at the earliest. The currency is for those that have none.
   # As the product: a price without a currency costs an hour only where that is less than by the price before. The one in force then
   # has "?;" and these prices in place of its currency, the one before first, unless ":full" follows the currency. Last, for each of
   # them too, is since when: "~" is from now.
   plan() {
     awk -v list="$2" -v cur="$3" -v now="$NOW" '
       function sorted(f, a, n, i, j, x) { n = split(f, a, ",") - 1; if (n < 1) return f
         for (i = 2; i <= n; i++) for (j = i; j > 1 && a[j] < a[j - 1]; j--) { x = a[j]; a[j] = a[j - 1]; a[j - 1] = x }
         f = ""; for (i = 1; i <= n; i++) f = f a[i] ","; return f }
       function before(top, i, k) { k = 0; for (i = 1; i <= n; i++) if (from[i] <= now && (!top || at[i] < at[top] || at[i] == at[top] && i < top) && (!k || at[i] >= at[k])) k = i; return k }
       function price(i, s) { s = cost[i]; gsub(" ", "/", s); return s }
       BEGIN { full = sub(/:full$/, "", cur) }
       $1 == "P" { p[$2] = $3 " " $4 " " sorted($5) }
       $1 == list && NF == 7 { n++; key[n] = $2; from[n] = $3; cost[n] = $4 " " $5 " " sorted($6); waits[n] = $7 == "?"; unit[n] = waits[n] ? cur : $7; seen[$3] = $3 <= now || p[$3] == cost[n] }
       END {
         for (f in p) if (!seen[f] && p[f] != "") { n++; key[n] = "~"; from[n] = f; cost[n] = p[f]; unit[n] = cur; add[n] = waits[n] = 1 }
         for (i = 1; i <= n; i++) at[i] = key[i] " " from[i]
         last = i = before(0)
         if (!full) while (i && waits[i]) { if (i != last) less = ";" price(i) "/" key[i] less; i = before(i) }
         if (i && waits[last] && !full) unit[last] = "?;" price(i) "/" unit[i] "/" key[i] less
         for (i = 1; i <= n; i++) {
           if (from[i] > now) { if (add[i] || p[from[i]] == cost[i]) print 2, from[i], cost[i], unit[i] }
           else if (i == last) print 1, from[i], cost[i], unit[i], key[i]
           else if ((from[i] in p) && from[i] != from[last] && !done[from[i]]++) print 0, from[i], cost[i], unit[i]
         } }' <<< "$1" | sort
   }
   # order <plan> <plan of the other clock>: " two" when the prices in force are in two currencies, and " two first" with a mark for
   # each two of them when the older one by the other clock is charged. As the product: no price is the least, then the lower amount,
   # and 0 is lower than any other in any currency. Only two amounts above 0 in two currencies are not compared: the older price is
   # charged, and that of the first list when they are as old. By the GB and by the card each has its own answer. A factor of 0 is no matter here: the
   # holdings of the other levels need the age.
   order() {
     awk '
       function above(x) { return x != "none" && x + 0 > 0 }
       function add(gb, card, since) { m[n]++; g[n, m[n]] = gb; c[n, m[n]] = card == "none" ? gb : card; t[n, m[n]] = since }
       $1 == 1 { n++; unit[n] = $6; many = split($6, e, ";")
         for (i = 2; i <= many; i++) { split(e[i], p, "/"); if (i == 2) unit[n] = p[4]; add(p[1], p[2], i == 2 ? p[5] : p[4]) }
         add($3, $4, $7) }
       END { if (n != 2 || unit[1] == unit[2]) exit
         if (unit[1] == "?" || unit[2] == "?") { print " two"; exit } # nothing was charged by that one
         for (i = 1; i <= m[1]; i++) for (j = 1; j <= m[2]; j++)
           marks = marks (t[2, j] < t[1, i] && (above(g[1, i]) && above(g[2, j]) || above(c[1, i]) && above(c[2, j])) ? 1 : 0)
         print " two" (marks ~ 1 ? " first" marks : "") }' <<< "$1"$'\n'"$2"
   }
   # bare <plan>: without since when.
   bare() { sed -E 's#/(20[0-9-]+T[0-9:]+Z|~)##g; s# (20[0-9-]+T[0-9:]+Z|~)$##' <<< "$1"; }
   # prices <prices> <currency>: the plan, and that of the other clock when it does not charge the same: after "clock" and their
   # order. Since when is there only for two currencies.
   prices() {
     local a s mark=''
     a=$(plan "$1" A "$2") || return 1
     if grep -q '^S' <<< "$1"; then s=$(plan "$1" S "$2") || return 1; mark=$(order "$a" "$s"); if [ -z "$mark" ]; then s=$(bare "$s"); fi; fi
     if [ -z "$mark" ]; then a=$(bare "$a"); fi
     if grep -q '^S' <<< "$1" && [ "$(sed '/^0/d' <<< "$s")" != "$(sed '/^0/d' <<< "$a")" ]; then a+=$'\nclock'$mark$'\n'$s; fi
     printf '%s' "$a"
   }
   show() {
     awk -v what="$1" '
       function by_level(f, a, i, n, t, x) { n = split(f, a, ",") - 1; for (i = 1; i <= n; i++) { split(a[i], x, "="); t = t ", x " x[2] " for level " x[1] }; return t }
       function price(gb, card) { return gb " a GB-hour, " card " a card-hour" }
       function name(unit) { return ", in " (unit == "?" ? "a currency that is not known" : unit == "units" ? "cost units" : unit) }
       function since(key) { return key ~ /^20/ ? " since " key : "" }
       !NF || $1 == 0 { next } $1 == "clock" { if (!n) print "             " what ": no price"; n = 0; what = what ", by the other clock"; next }
       { n++; text = price($3, $4) name($6) since($7) by_level($5); less = " where that costs less"; many = split($6, c, ";")
         if (many > 1) { split(c[2], p, "/"); text = price(p[1], p[2]) name(p[4]) since(p[5]) by_level(p[3]); for (i = 3; i <= many; i++) { split(c[i], p, "/"); text = text ", or " price(p[1], p[2]) since(p[4]) by_level(p[3]) less }; text = text ", or " price($3, $4) since($7) by_level($5) less }
         print "             " what ": " ($1 == 1 ? "in force" : "from " $2) ": " text }
       END { if (!n) print "             " what ": no price" }' <<< "$2"
   }
   # choice <pool> <plan>: what the product charged where the older one of two currencies counted, and which answer keeps that. A
   # level is named where one of the two factors is 0: it can pay by the other list then.
   choice() {
     awk -v pool="$1" '
       function pick(a, b) { return a == "none" || b == "none" ? 0 : a + 0 > 0 && b + 0 > 0 ? (since[2] < since[1] ? 2 : 1) : b + 0 < a + 0 ? 2 : 1 }
       function charged(a, b, i, k) { k = pick(a, b); for (i = 1; i <= 2; i++) if (k != i && (k ? a + 0 > 0 || b + 0 > 0 : (i == 1 ? a : b) != "none")) other[i] = 1; return k }
       function times(price, i, level) { return price == "none" ? price : price * ((i, level) in factor ? factor[i, level] : 1) }
       function text(i, level, amount) { return i ? amount ((i, level) in factor ? " x " factor[i, level] : "") " in " (unit[i] == "units" ? "cost units" : unit[i]) : "no price" }
       function sizes(level, i, j) {
         i = charged(times(g[1], 1, level), times(g[2], 2, level)); j = charged(times(c[1] == "none" ? g[1] : c[1], 1, level), times(c[2] == "none" ? g[2] : c[2], 2, level))
         return "for a slice " text(i, level, g[i] " a GB-hour") ", and for a whole card " text(j, level, c[j] == "none" ? g[j] " a GB-hour" : c[j] " a card-hour") }
       function run(i) { return "bash restore-pools.sh " pool "=" (unit[i] == "units" ? "none" : unit[i]) }
       $1 == 1 { n++; g[n] = $3; c[n] = $4; unit[n] = $6; since[n] = $7
         many = split($5, f, ",") - 1; for (i = 1; i <= many; i++) { split(f[i], x, "="); factor[n, x[1]] = x[2]; if (x[2] + 0 == 0 && !(x[1] in free)) { free[x[1]]; level[++levels] = x[1] } } }
       END { said = sizes(""); for (l = 1; l <= levels; l++) said = said "; of level " level[l] " " sizes(level[l])
         print "The product charged " said ". Put back together, both prices would count from now, and the older one would not be charged any more. " \
           (other[1] && other[2] ? "Neither currency alone charges all of that: choose one, correct the bills of the rest by hand, and run it again with it: " run(1) " or " run(2) : "The prices of one clock alone do: run it again with their currency: " run(other[1] ? 2 : 1)) }' <<< "$2"
   }
   # charged <prices> <currency> <time>: what these prices charge at that time, by the other clock too when that differs, and after
   # "#" their order.
   charged() {
     local NOW=$3 a s mark=''
     a=$(plan "$1" A "$2" | sed -n '/^1/p')
     if grep -q '^S' <<< "$1"; then s=$(plan "$1" S "$2" | sed -n '/^1/p'); mark=$(order "$a" "$s"); if [ -z "$mark" ]; then a=$(bare "$a") s=$(bare "$s"); fi
       a=$(show '' "$a") s=$(show '' "$s"); if [ "$s" != "$a" ]; then a+=", or $s by the other clock"; fi
     else a=$(show '' "$(bare "$a")"); fi
     sed 's/  *: in force: / /g; s/  *: no price/ no price/g; s/^ //' <<< "$a#$mark"
   }
   # currency <pool>: that of its prices as the command line says it, in UNIT, and in FULL ":full" when it says that too.
   currency() { UNIT='?' FULL=; if [[ "$GIVEN" =~ " $1="([A-Za-z]+)(:full)?" " ]]; then UNIT=${BASH_REMATCH[1]} FULL=${BASH_REMATCH[2]}; if [ "$UNIT" = none ]; then UNIT=units; fi; fi; }
   # billed <pool> <saved prices> <its prices>: when it was billed at another price than the saved one of that time, each period
   # since its first price, with both. A price counts from when the controller applied it, not from its own date. One without a
   # currency and with none before it was not billed. One that only the settings have was not billed either. The
   # prices that the command line chose, as a fourth, are right too.
   billed() {
     local from='' to was is all='' wrong= when='s/ since 20[0-9TZ:-]*//g'
     while read -r to; do
       if [ -n "$from" ]; then
         is=$(past "$3" "$from") was=$(past "$2" "$from")
         if [ "$(sed "$when" <<< "$is")" = "$(sed "$when" <<< "$was")" ] || { [ -n "${4-}" ] && [ "$(sed "$when" <<< "$is")" = "$(charged "$4" "$UNIT$FULL" "$from" | sed "$when")" ]; }; then was="the same"; else wrong=1; fi
         all+="             $from to $to: billed ${is%#*}; at the backup ${was%#*}"$'\n'
       fi
       from=$to
     done < <({ sed 's/^/is /' <<< "$3"; sed 's/^/was /' <<< "$2"; } | awk -v now="$NOW" '
       $1 == "is" && NF == 8 && ($3 < now || $4 < now) { at[$3]; if (first == "" || $3 < first) first = $3; if ($3 > now) ahead = 1 }
       $1 == "was" && NF == 8 && $3 < now { at[$3] }
       END { if (first == "") exit; for (t in at) if (t >= first) print t; print ahead ? "the restore" : now }' | sort)
     if [ -n "$wrong" ]; then echo "CHECK      pool $1 was billed at other prices than those of the backup. All it was billed at until now:"; printf '%s' "$all"; fi
   }
   # past <prices> <time>: what the product charged by the applied prices at that time.
   past() {
     charged "$(awk -v t="$2" 'NF == 1 || NF == 7 && $2 <= t' <<< "$1")" '?' "$2" | sed -E 's/[^ ]+ a GB-hour, [^ ]+ a card-hour, in a currency that is not known( since 20[0-9TZ:-]*)?(, x [^ ,]+ for level [^ ,]+)*/no price/g'
   }
   # wanted <pool> <saved prices>: what the pool needs, in WANT, the same with since when in SAID, and of the saved prices those
   # that it comes from, in KEPT.
   # Both lists would count from the same time, so the older price would not be the older one any more: where that one was charged,
   # only the list of the named currency. Everywhere else both lists charge what they did.
   wanted() {
     local keep=''
     currency "$1"
     KEPT=$2 WANT=$(prices "$2" "$UNIT$FULL")
     if [[ "$WANT" == *' first'* ]]; then keep=$(awk -v unit="$UNIT" '$1 == "clock" { other = 1 } $1 == 1 && $6 == unit { print other ? "/^A/d; s/^S/A/" : "/^S/d" }' <<< "$WANT"); fi
     if [ -n "$keep" ]; then KEPT=$(sed "$keep" <<< "$2") WANT=$(prices "$KEPT" "$UNIT$FULL"); fi
     SAID=$WANT WANT=$(bare "$WANT")
   }
   # look <pool> <saved settings> <saved status>: the prices that the pool needs (WANT), those it has in its settings (ITS) and
   # applied (APPLIED), and what these charge with the saved settings (IS).
   look() {
     local now
     BACK=$(saved "$1" "$2" "$3" "$PRICES")
     wanted "$1" "$BACK"
     VERSION=$(oc get $P "$1" -o jsonpath='{.metadata.resourceVersion}' < /dev/null)
     SPEC=$(oc get $P "$1" -o jsonpath='{.spec}' < /dev/null)
     now=$(oc get $P "$1" -o "$PRICES" < /dev/null)
     ITS=$(sed '/^[AS]/d' <<< "$now") APPLIED=$(sed '/^P/d' <<< "$now")
     IS=$(bare "$(prices "$(sed '/^[AS]/d' <<< "$BACK")"$'\n'"$APPLIED" '?')")
     CLOSED=${2/\"enabled\":true/\"enabled\":false}
   }
   # as_status <plan>: the plan as a status holds it. What has begun counts from now; the last of them is in force.
   as_status() {
     awk -v now="$NOW" 'function levels(f, a, i, n, t, x) { n = split(f, a, ",") - 1; if (n < 1) return ""
         for (i = 1; i <= n; i++) { split(a[i], x, "="); t = t (i > 1 ? "," : "") "{\"level\":\"" x[1] "\",\"factor\":\"" x[2] "\"}" }; return ",\"levelFactors\":[" t "]" }
       /^[012] / { printf "%s{\"from\":\"%s\",\"effectiveFrom\":\"%s\"%s%s%s%s}", (n++ ? "," : ""), $2, ($1 == 2 ? $2 : now), ($3 == "none" ? "" : ",\"costPerGBHour\":\"" $3 "\""),
       ($4 == "none" ? "" : ",\"costPerCardHour\":\"" $4 "\""), levels($5), ($6 == "?" ? ",\"currencyUnread\":true" : $6 == "units" ? "" : ",\"currency\":\"" $6 "\"") }' <<< "$1"
   }
   # restored: WANT as the status of the pool.
   restored() {
     local other=null
     if [[ "$WANT" == *clock* ]]; then other="{\"applied\":[$(as_status "${WANT#*clock}")]}"; fi
     echo "{\"appliedPricing\":[$(as_status "${WANT%clock*}")],\"pricingByServerClock\":$other}"
   }
   # put_prices <pool>: writes WANT where the controller keeps the prices it has applied. It never changes the currency of one that is there.
   put_prices() { oc patch $P "$1" --subresource=status --type=merge -p "{\"metadata\":{\"resourceVersion\":\"$VERSION\"},\"status\":$(restored)}" < /dev/null > /dev/null; }
   # question <pool>: what the administrator has to say before the pool can charge what it did, nothing when it can.
   question() {
     local other=
     if [[ "$WANT" == *' two'* ]]; then other=". It had prices in two currencies too, by two clocks that differed: where the older one of them was charged, your answer brings back only the prices of the clock with that currency in force"; fi
     if [[ "$WANT" == *';'* ]]; then echo "the currency of its price in force was not known, so an hour was charged by it only where that costs less than by the price before. Put back with a currency it counts in full from now on, also where it costs more. If that is right, run it again with the currency and :full, for example: bash restore-pools.sh $1=EUR:full, or $1=none:full for cost units. If not, take that price out of its settings and its applied prices in pools.txt, and in your Git tool, and run it again$other"; return; fi
     if [[ "$WANT" == *' first'* ]]; then echo "it had prices in two currencies, by two clocks that differed. $(choice "$1" "$SAID")"; return; fi
     if grep -q '^[12].*?$' <<< "$WANT"; then echo "the backup does not say the currency of its prices. Run it again with that currency, for example: bash restore-pools.sh $1=EUR, or $1=none for cost units$other"; return; fi
     other=$(awk '$1 == 0 { over[$2] } $1 == 1 { for (d in over) if (d > $2) print " " d; split("", over) }' <<< "$WANT" | sort -u | tr -d '\n')
     if [ -n "$other" ]; then echo "take the prices of these dates out of its settings in pools.txt, and in your Git tool, because an older one had replaced them, and run it again:$other"; fi
   }
   # The discounts of a team, in the form of the prices of a pool, so that plan reads them: the percent, and % for the second cost.
   OFF='go-template={{range .spec.discounts}}P {{.from}} {{.percent}} % -{{"\n"}}{{end}}{{with .status}}{{range .appliedDiscounts}}A {{.effectiveFrom}} {{.from}} {{.percent}} % - units{{"\n"}}{{end}}{{range $k, $v := .}}{{if eq $k "discountsByServerClock"}}S{{"\n"}}{{range $v.applied}}S {{.effectiveFrom}} {{.from}} {{.percent}} % - units{{"\n"}}{{end}}{{end}}{{end}}{{end}}'
   # had <discounts> <time> [all]: what a team has off at that time, the larger by the two clocks; with "all" what is to come too.
   had() {
     local NOW=$2
     { plan "$1" A units; if grep -q '^S' <<< "$1"; then plan "$1" S units; fi; } | awk -v all="${3-}" '
       $1 == 1 && $3 + 0 > most { most = $3 + 0 } all && $1 == 2 && !seen[$2]++ { later = later ", " $3 + 0 " % off from " $2 }
       END { print (most ? most " % off" : "nothing off") later }'
   }
   # discounted <team> <saved discounts> <its discounts>: when it had something else off than at the backup, each period since then.
   discounted() {
     local from=$END to was is all='' wrong=
     while read -r to; do
       if [ "$to" = on ]; then is=$(had "$3" "$NOW" all) was=$(had "$2" "$NOW" all) from="from now"
       else is=$(had "$(awk -v t="$from" 'NF == 1 || NF == 7 && $2 <= t' <<< "$3")" "$from") was=$(had "$2" "$from") from+=" to"; fi
       if [ "$is" = "$was" ]; then was="the same"; else wrong=1; fi
       all+="             $from $to: $is; at the backup $was"$'\n'
       from=$to
     done < <(awk -v end="$END" -v now="$NOW" 'NF > 1 && $2 > end && $2 < now { print $2 } END { print now; print "on" }' <<< "$2"$'\n'"$3" | sort -u)
     if [ -n "$wrong" ]; then echo "CHECK      team $1 did not have the discounts of the backup. All it had off since the backup:"; printf '%s' "$all"; fi
   }
   stay() { echo "STOPPED    pool $1 stays closed: $2"; echo "$1" >> stay-closed.txt; }
   : > lost-pools.txt; : > ready-pools.txt; : > stay-closed.txt
   while IFS=$'\t' read -r name uid saved status; do
     row=$(oc get $P "$name" -o go-template='{{.metadata.uid}} {{.metadata.generation}} {{.metadata.resourceVersion}} {{with .metadata.annotations}}{{index . "opengpuaas.io/restore"}}{{end}}' < /dev/null)
     read -r now generation version mark <<< "$row"
     spec=$(oc get $P "$name" -o jsonpath='{.spec}' < /dev/null)
     if [ -z "$status" ]; then status='{}'; fi
     if [ "$now" != "$uid" ] && { [ "$generation" = 1 ] || [ "$mark" = closed ]; }; then
       change "$name" "$version" '"closed"' '{"enabled":false}'
       printf '%s\t%s\t%s\n' "$name" "$saved" "$status" >> lost-pools.txt; echo "closed     pool $name"
       continue
     fi
     if [ "$spec" = "$saved" ]; then echo "same       pool $name"; else echo "DIFFERENT  pool $name: kept"; fi
     if [ "$now" != "$uid" ]; then
       back=$(saved "$name" "$saved" "$status" "$PRICES") pool=$(oc get $P "$name" -o "$PRICES" < /dev/null)
       had=$(prices "$back" '?') is=$(prices "$pool" '?')
       wanted "$name" "$back"
       if [ "$(bare "$is" | sed '/^0/d')" != "$(bare "$had" | sed '/^0/d')" ] && [ "$(bare "$is" | sed '/^0/d')" != "$(sed '/^0/d' <<< "$WANT")" ]; then echo "CHECK      pool $name, made again since the backup, does not charge the same"; show "at the backup" "$had"; show "now" "$is"; fi
       billed "$name" "$back" "$pool" "$KEPT"
     fi
   done < pools.txt
   while IFS=$'\t' read -r name saved status; do
     clock # once: a price that is written again counts from the same time
     look "$name" "$saved" "$status"
     other=$(awk '$1 == "P" && $2 !~ /^20[0-9-]+T[0-9:]+Z$/ { printf " %s", $2 }' <<< "$BACK")
     if [ -n "$other" ]; then stay "$name" "write these dates of pools.txt in UTC, as 2026-12-31T00:00:00Z, and run it again:$other"; continue; fi
     other=$(question "$name")
     if [ -n "$other" ]; then stay "$name" "$other"; show "at the backup" "$SAID"; continue; fi
     billed "$name" "$BACK" "$APPLIED"
     # First closed and no price in the settings, then the applied prices, then the settings: the controller must not see a price there
     # that is not applied, it would give it the currency of today. A price to come stays applied only with the settings, so the
     # applied prices are looked at again after them.
     put=
     for i in {1..10}; do
       if [ "$SPEC" != "$CLOSED" ] && { [ -n "$ITS" ] || [[ "$SPEC" == *'"enabled":true'* ]]; }; then change "$name" "$VERSION" '"closed"' '{"enabled":false,"pricing":null}' || sleep 1
       elif [ "$(sed '/^2/d' <<< "$IS")" != "$(sed '/^2/d' <<< "$WANT")" ]; then put_prices "$name" || sleep 1
       elif [ "$SPEC" != "$CLOSED" ]; then change "$name" "$VERSION" '"closed"' "$CLOSED" || sleep 1
       elif [ "$IS" != "$WANT" ]; then put_prices "$name" || sleep 1
       else put=1; break; fi
       look "$name" "$saved" "$status"
     done
     if [ -z "$put" ]; then stay "$name" "its settings or its prices do not stay as they were saved. Stop the tool that changes them, or correct the error shown, and run it again"; show "needed" "$WANT"; show "now" "$IS"; continue; fi
     printf '%s\t%s\t%s\n' "$name" "$saved" "$status" >> ready-pools.txt; echo "put back   pool $name"
   done < lost-pools.txt
   TEAMS=gputeams.opengpuaas.io stopped=
   while IFS=$'\t' read -r name uid saved status; do
     if [ -z "$status" ]; then status='{}'; fi
     clock
     back=$(saved "$name" "$saved" "$status" "$OFF" GPUTeam)
     spec=$(oc get $TEAMS "$name" --ignore-not-found -o jsonpath='{.spec}' < /dev/null)
     if [ "$spec" = "$saved" ]; then echo "same       team $name"
     elif [ -n "$spec" ]; then echo "DIFFERENT  team $name: kept"
     else
       other=$(awk '$1 == "P" && $2 !~ /^20[0-9-]+T[0-9:]+Z$/ { printf " %s", $2 }' <<< "$back")
       if [ -n "$other" ]; then stopped=1; echo "STOPPED    team $name is not added: write these dates of teams.txt in UTC, as 2026-12-31T00:00:00Z, and run it again:$other"; continue; fi
       was=$(had "$back" "$NOW" all) is=$(had "$(sed '/^[AS]/d' <<< "$back")" "$NOW" all)
       if [ "$is" != "$was" ]; then stopped=1; echo "STOPPED    team $name is not added: with its settings in teams.txt it would not have what it had off. Correct its discounts there, and in your Git tool, and run it again"
         echo "             at the backup: $was"; echo "             with its settings: $is"; continue; fi
       echo "{\"apiVersion\":\"opengpuaas.io/v1alpha1\",\"kind\":\"GPUTeam\",\"metadata\":{\"name\":\"$name\"},\"spec\":$saved}" | oc create --validate=strict -f - > /dev/null; echo "added      team $name"
     fi
     if [ "$(oc get $TEAMS "$name" -o jsonpath='{.metadata.uid}' < /dev/null)" = "$uid" ]; then continue; fi
     # Another object than at the backup: its discounts count from when the controller takes them over.
     for i in {1..30}; do
       its=$(oc get $TEAMS "$name" -o "$OFF" < /dev/null)
       if [[ "$its" != P* || "$its" == *$'\n'[AS]* ]]; then break; fi
       sleep 1
     done
     if [[ "$its" == P* && "$its" != *$'\n'[AS]* ]]; then stopped=1; echo "STOPPED    team $name: the controller does not take over its discounts. Find out why, and run it again"; continue; fi
     clock
     discounted "$name" "$back" "$its"
   done < teams.txt
   if [ -n "$stopped" ]; then echo "STOPPED: the pools it closed stay closed until these teams are right"; exit 1; fi
   oc get gpureservations.opengpuaas.io -A -o go-template='{{range .items}}{{.spec.pool}} {{.metadata.creationTimestamp}} {{.metadata.namespace}}/{{.metadata.name}}{{range .status.conditions}}{{if and (eq .type "Reserved") (eq .status "True")}} holds a GPU since {{.lastTransitionTime}}{{end}}{{end}}{{"\n"}}{{end}}' > reservations.txt
   while read -r pool created what; do
     if [[ "$created" > "$END" ]] && cut -f1 lost-pools.txt | grep -qxF "$pool"; then echo "CAME IN    pool $pool, $created, $what" | tee -a came-in.txt; fi
   done < reservations.txt
   while IFS=$'\t' read -r name saved status; do
     on=true; [[ "$saved" == *'"enabled":true'* ]] || on=false
     clock
     look "$name" "$saved" "$status"
     if [ "$SPEC" != "$CLOSED" ] || [ "$IS" != "$WANT" ] || ! change "$name" "$VERSION" null "{\"enabled\":$on}"; then stay "$name" "it was changed while this script ran. Run it again"; continue; fi
     echo "enabled=$on  pool $name"
   done < ready-pools.txt
   if [ -s stay-closed.txt ]; then echo "STOPPED: these pools stay closed: $(paste -sd ' ' stay-closed.txt)"; exit 1; fi
   echo "DONE"
   EOF
   ```

   ```sh
   bash restore-pools.sh
   ```

   It must end with "DONE". If it stops before, the pools it closed stay closed: nobody gets a new GPU there, and what runs goes on. Correct the error it shows and run it again; do not change these pools meanwhile, and stop a Git tool that applies them. "CAME IN" lines, also in `came-in.txt`, are reservations made in a lost pool since the backup. Some may have come in without a quota or a right check while the pool was open: look at each one.

   "STOPPED    team ..." keeps every closed pool closed, since its hours would cost something else than before. A team "is not added" when its settings do not say what it had off, for example because an edit of a discount already in force was ignored, or because an older date was added later. Correct its line in your copy of `teams.txt`, so that "with its settings" becomes what is shown "at the backup": change the percent of the date that was in force, put that entry back when it is missing, or take out a later one. `appliedDiscounts` in the same line has its date and percent. Do not give an entry another date, or add one with a new date: the script would take it for a discount of the backup. Keep the original file.

   "STOPPED ... stays closed" says what to do. Four cases need an answer from you:

   - **"the backup does not say the currency of its prices"**: the controller had not seen a price yet, or could not read the currency. Find the currency in the last export of **Usage and billing**, and check the prices shown "at the backup". Then name it for each such pool, for example `bash restore-pools.sh gpu-a=EUR gpu-b=none`; `none` is for cost units. The currency setting stays as it is.
   - **"the currency of its price in force was not known"**: until the controller can read the currency, such a price costs an hour only where that is less than by the price before it. "at the backup" shows both. A price that is put back with a currency counts in full, so a rise would cost more from the restore on. Choose one: when the new price is right from now on, run it again with the currency and `:full`, for example `bash restore-pools.sh gpu-a=EUR:full`. Or keep the price before: take the entry with the date of the new price out of the line of the pool in your copy of `pools.txt`, everywhere it is in that line, and out of your Git tool.
   - **"it had prices in two currencies"**: the currency was changed while two clocks differed. The line says what the product charged for a slice and for a whole card, and for a service level where a factor of 0 makes it free, and "at the backup" shows both prices, each with the time since when it counted. When one of the two lists has no price for a size, the product charges nothing for it. Otherwise it charges the lower price, and 0 is lower than any other amount, in any currency. It does not compare two amounts above 0 in two currencies: there it charged the older price. After a restore both would count from the same moment, so the script does not put such a pair back together; it puts both lists back without a question wherever the bill stays the same. The line names the currency that keeps the bill, or says that none does. Only the prices of the clock with that currency come back, for slices and for whole cards, those to come too; a price to come whose currency the backup does not say gets the one you name.
   - **"take the prices of these dates out of its settings"**: a price with an older date had replaced them. Take exactly these entries out of the line of the pool in your copy of `pools.txt`; keep the original file.

   "CHECK" says that running reservations are, or were, billed at other prices than those of the backup. Keep what the script shows, also when you run it again: a later run does not repeat the periods of a pool it has put back. When you gave an answer for a pool, give the same one each time: without it, a later run shows the hours since the restore as billed at other prices, and these are right at the prices you chose.

   - "was billed at other prices than those of the backup": something gave the new pool prices before the restore, for example a Git tool, and they had the currency of that day. Below it is each period, with the price that was billed and the one "at the backup" for that same period. In your billing system, correct the hours of each period to the price "at the backup" of that period, and leave those with "the same" as they are. An hour of a service level that is named costs the price times the number after "x", also where the prices of two clocks are compared; when only that number differs, correct only the hours of that level. Step 10 does not list these hours, because they have a price; but a period "billed no price" is in step 10, so correct it only there. "at the backup no price" says that the product charged nothing then: take these hours out of the bill, unless the price was in the settings only (step 10 names it as "NOT USED"): then decide which is right. "or ... where that costs less" is a price whose currency was not known: it was charged only where it is lower, for the size of that reservation, than the price before it. A price "in a currency that is not known" was not charged. Where "by the other clock" is shown too, there were two lists of prices. Find the price of each list for the size of that reservation: whole cards pay the card price when there is one, all else the GB price. When one list has no price for it, nothing was charged. Otherwise the lower one was charged, and 0 is lower than any other amount, in any currency. Only of two amounts above 0 in two currencies the older one was charged, that with the earlier time after "since", and the first one shown when both have the same time. "to the restore" is a period whose start the clock of the controller put later than now: look for its hours in the export. A lost pool has its saved prices again from the time where the last period ends.
   - "made again since the backup, does not charge the same": somebody has changed the new pool, so it is kept as it is, in service. Its running reservations are billed at the prices shown "now"; read two prices by two clocks as above. If these are wrong, add a new price from now on, and correct the hours before it in your billing system: those of the periods as above, and those since the script ran.
   - "team ... did not have the discounts of the backup": the team was lost for a while, or somebody made it again with other discounts. The hours of its reservations have a price, so step 10 does not list them. Below it is each period since the backup, with what the team had off and what it has off "at the backup" for that same period; when two clocks differed, the larger discount counts. In your billing system, correct the hours of each period to the discount "at the backup", and leave those with "the same" as they are. The first period begins at the backup, and the team was lost later: in the export for administrators, the hours that already show the discount of the backup in `discount_percent` are right. When the line "from now on" differs, the team is kept as somebody made it: add the right discount to it from now on, and correct the hours until then.
5. Add the records that had ended. It must say "DONE". Records that are in the cluster are kept as they are. `--validate=strict` stops the restore when this version does not know a field of the backup.

   ```sh
   oc create --validate=strict -f billing-records.yaml -l 'billing.opengpuaas.io/end-month!=open' > created.txt 2> refused.txt
   added=$(grep -c created created.txt) kept=$(grep -c AlreadyExists refused.txt) all=$(grep -vc '/end-month: open$' <(grep '/end-month: ' billing-records.yaml))
   grep -v AlreadyExists refused.txt
   if [ $((added + kept)) = "$all" ]; then echo "DONE: $added added, $kept kept"; else echo "STOPPED: $added added, $kept kept, of $all"; fi
   ```

6. Add the records that had not ended. First write this file, once:

   ```sh
   cat > restore-open.sh <<'EOF'
   set -euo pipefail
   R=gpuusagerecords.opengpuaas.io END=$(cat backup-time.txt) NOW=$(oc auth whoami -o jsonpath='{.metadata.creationTimestamp}')
   if [[ ! "$END" =~ ^20[0-9-]{8}T[0-9:]{8}Z$ || "$END" > "$NOW" ]]; then echo "STOPPED: the time of the backup, '$END', is wrong or later than now, $NOW"; exit 1; fi
   # All that decides an amount. An end is final: an interval without one can have ended since.
   INTERVALS='size {{.spec.memory}} {{or .spec.cards 0}}{{"\n"}}{{range .spec.intervals}}{{.start}} {{.team}} {{.organisation}} {{.level}} {{.kind}} {{.costPerGBHour}} {{.costPerCardHour}} {{.currency}} {{.levelFactor}} {{.discountPercent}} {{or .pausedCards 0}}{{"\n"}}{{if .end}}end {{.start}} {{.end}} {{.claimCreated}} {{.undated}} {{.wrongEnd}}{{"\n"}}{{end}}{{if .undated}}undated {{.start}}{{"\n"}}{{end}}{{end}}{{range .spec.overruns}}over {{.start}}{{"\n"}}{{end}}'
   by_hand() {
     echo "BY HAND  $rns/$rname: $1"
     oc create --dry-run=client -f one.json -o go-template='{{$r := .spec}}{{.spec.reservation.namespace}}/{{.spec.reservation.name}}: memory {{.spec.memory}}{{with .spec.cards}}, {{.}} whole cards{{end}}{{"\n"}}{{range .spec.intervals}}  {{.start}} to {{if .end}}{{.end}}{{else}}the backup{{end}}, team {{.team}}, price {{or .costPerGBHour "none"}} a GB-hour, {{or .costPerCardHour "none"}} a card-hour{{if or .costPerGBHour .costPerCardHour}}, in {{or .currency "cost units"}}{{end}}{{if .levelFactor}}, x {{.levelFactor}} for level {{.level}}{{end}}{{with .discountPercent}}, {{.}} % off{{end}}{{if .undated}}, NOT CHARGED: undated{{end}}{{if .wrongEnd}}, NOT CHARGED: wrong end{{end}}{{if and .pausedCards $r.cards}} PAUSED {{$r.memory}} {{$r.cards}} {{.pausedCards}}{{end}}{{"\n"}}{{end}}{{range .spec.overruns}}  NOT CHARGED after {{.possibleEnd}}: the hours that start {{.start}}{{"\n"}}{{end}}' |
       awk '# Cards whose billing was paused: the size without them.
         match($0, / PAUSED .*$/) { split(substr($0, RSTART + 1), p, " "); n = p[4] + 0 < p[3] + 0 ? p[3] - p[4] : 0; unit = p[2]; sub(/^[0-9.]+/, "", unit)
           $0 = substr($0, 1, RSTART - 1) ", ONLY FOR memory " p[2] / p[3] * n unit ", " n " whole cards" }
         { print }' >> by-hand.txt
   }
   : > by-hand.txt
   if ! grep -q '/end-month: open$' billing-records.yaml; then echo "DONE: the backup has no record that had not ended"; exit 0; fi
   oc create --dry-run=client -f billing-records.yaml -l billing.opengpuaas.io/end-month=open -o jsonpath='{@}{"\n"}' > open.txt
   while read -r record; do
     printf '%s\n' "$record" > one.json
     row=$(oc create --dry-run=client -f one.json -o go-template='{{.metadata.name}} {{.spec.reservation.namespace}} {{.spec.reservation.name}} {{len .spec.intervals}}{{range .spec.intervals}} {{.start}} {{if .end}}{{.end}}{{else}}open{{end}}{{end}}')
     read -r name rns rname n rest <<< "$row"
     start=$(echo "$rest" | awk '{print $(NF-1)}') last=$(echo "$rest" | awk '{print $NF}')
     # A record of this reservation is in the cluster: it is never touched.
     oc get $R "$name" -n opengpuaas --ignore-not-found -o go-template="$INTERVALS" < /dev/null > now.txt
     if [ -s now.txt ]; then
       oc create --dry-run=client -f one.json -o go-template="$INTERVALS" > saved.txt
       if grep -vxFf now.txt saved.txt > /dev/null; then by_hand "its record was written again and lacks hours of the backup, or has them with another price or size"; else echo "kept     $rns/$rname"; fi
       continue
     fi
     row=$(oc get gpureservations.opengpuaas.io "$rname" -n "$rns" --ignore-not-found -o go-template='{{.metadata.uid}}{{range .status.conditions}}{{if eq .type "Reserved"}} {{.status}} {{.lastTransitionTime}}{{end}}{{end}}' < /dev/null)
     read -r uid held since <<< "$row" || true
     if [ "$uid" != "$name" ]; then
       # The reservation is gone: the record is added already closed, at the time of the backup.
       i=$((n - 1)) close="" end=$last
       if [ "$last" = open ]; then
         end=$END; if [[ "$end" < "$start" ]]; then end=$start; fi
         close="{\"op\":\"add\",\"path\":\"/spec/intervals/$i/end\",\"value\":\"$end\"},{\"op\":\"add\",\"path\":\"/spec/intervals/$i/closeReason\",\"value\":\"Orphaned\"},"
       fi
       # The end month is that of the latest end: with a wrong clock it need not be the last one.
       latest=$( { printf '%s\n' $rest | awk 'NR % 2 == 0 && $0 != "open"'; echo "$end"; } | sort | tail -n 1)
       oc patch --local -f one.json --type=json -o json -p "[$close{\"op\":\"add\",\"path\":\"/spec/endReason\",\"value\":\"Orphaned\"},{\"op\":\"replace\",\"path\":\"/metadata/labels/billing.opengpuaas.io~1end-month\",\"value\":\"${latest:0:7}\"}]" > closed.json
       oc create --validate=strict -f closed.json > /dev/null
       echo "closed   $rns/$rname at $end, record $name"
     elif [ "$last" = open ] && { [ "$held" != True ] || [[ "$since" > "$END" ]]; }; then
       by_hand "it lost its GPU after the backup"
     else
       oc create --validate=strict -f one.json > /dev/null
       echo "added    $rns/$rname, record $name"
     fi
   done < open.txt
   echo "DONE"
   EOF
   ```

   Then run it. It must end with "DONE". If it stops before, correct the error it shows and run it again: what is done is kept.

   ```sh
   bash restore-open.sh
   ```

   Keep what it shows: the records it "added" or "closed". If you find later that the backup was the wrong one, leave these records as they are: they can hold new hours by then. Compare them with the right backup in the export of **Usage and billing**, and correct the amounts in your billing system.
7. Lines with "BY HAND" are reservations whose hours the cluster cannot get back without risk. `by-hand.txt` has their size and their hours up to the backup, with team, price and currency. Cost units are not money. Do not bill the hours it calls "NOT CHARGED": the product had set them aside. Where it shows two prices, whole cards pay the card price and all else the GB price, never both. An hour costs that price times the number after "x", less the "% off", when there are any. Bill the hours of a line with "ONLY FOR" for the size it shows, not for the whole reservation: the billing of the other cards was paused. In your billing system, take the hours **before** the time in `backup-time.txt` from `by-hand.txt`, and the hours **after** it from the export of **Usage and billing**. Never add both for the same hours: the export can show the whole hold again, at today's team and price. In the export, cut a row that began before that time.
8. Restart the controller, so that the metrics count the records:

   ```sh
   oc rollout restart deployment/opengpuaas-controller -n opengpuaas
   ```

9. Check the result. The first commands compare every ended record of the backup with the cluster and must say "ALL THERE". The last one must show only "kept" and "BY HAND" lines, then "DONE".

   ```sh
   FIELDS='{.metadata.name}{"\t"}{.metadata.labels}{"\t"}{.spec}{"\n"}'
   oc create --dry-run=client -f billing-records.yaml -l 'billing.opengpuaas.io/end-month!=open' -o jsonpath="$FIELDS" > saved-ended.txt &&
   oc get gpuusagerecords.opengpuaas.io -n opengpuaas -o jsonpath="{range .items[*]}$FIELDS{end}" > cluster.txt &&
   sort saved-ended.txt > a.txt && sort cluster.txt > b.txt && [ -z "$(comm -23 a.txt b.txt)" ] && echo "ALL THERE"
   bash restore-open.sh
   ```

10. Only when pools were lost: list the hours that have no price, because their pool had none for a while. It uses the prices the pool charged at the backup, each in its own currency. First write this file, once:

   ```sh
   cat > unpriced.sh <<'EOF'
   set -euo pipefail
   END=$(cat backup-time.txt) NOW=$(oc auth whoami -o jsonpath='{.metadata.creationTimestamp}')
   if [[ ! "$END" =~ ^20[0-9-]{8}T[0-9:]{8}Z$ || "$END" > "$NOW" ]]; then echo "STOPPED: the time of the backup, '$END', is wrong or later than now, '$NOW'"; exit 1; fi
   oc get gpupools.opengpuaas.io -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.uid}{"\n"}{end}' > pools-now.txt
   # Each pool that was lost (L: it is another object now) with its saved prices. A is a price as the
   # controller applied it, with its currency, S one by the other clock when the pool had two lists (N); P one of the settings: it
   # never charged anything by itself. U is a P that a list does not have.
   while IFS=$'\t' read -r name uid saved status; do
     if grep -qxF "$name"$'\t'"$uid" pools-now.txt; then continue; fi
     if [ -z "$status" ]; then status='{}'; fi
     echo "L $name"
     printf '{"apiVersion":"opengpuaas.io/v1alpha1","kind":"GPUPool","metadata":{"name":"%s"},"spec":%s,"status":%s}\n' "$name" "$saved" "$status" |
       oc create --dry-run=client -f - -o go-template='{{$n := .metadata.name}}{{with .status}}{{range .appliedPricing}}A {{$n}} {{.effectiveFrom}} {{.from}} {{or .costPerGBHour "none"}} {{or .costPerCardHour "none"}} {{if .currencyUnread}}?{{else}}{{or .currency "units"}}{{end}}{{range .levelFactors}} {{.level}}={{.factor}}{{end}}{{"\n"}}{{end}}{{range $k, $v := .}}{{if eq $k "pricingByServerClock"}}N {{$n}}{{"\n"}}{{range $v.applied}}S {{$n}} {{.effectiveFrom}} {{.from}} {{or .costPerGBHour "none"}} {{or .costPerCardHour "none"}} {{if .currencyUnread}}?{{else}}{{or .currency "units"}}{{end}}{{range .levelFactors}} {{.level}}={{.factor}}{{end}}{{"\n"}}{{end}}{{end}}{{end}}{{end}}{{range .spec.pricing}}P {{$n}} {{.from}} {{.from}} {{or .costPerGBHour "none"}} {{or .costPerCardHour "none"}} ?{{range .levelFactors}} {{.level}}={{.factor}}{{end}}{{"\n"}}{{end}}'
   done < pools.txt > applied.txt
   other=$(awk '$1 == "P" && $3 !~ /^20[0-9-]+T[0-9:]+Z$/ { printf " %s %s", $2, $3 }' applied.txt)
   if [ -n "$other" ]; then echo "STOPPED: write these dates of pools.txt in UTC, as 2026-12-31T00:00:00Z, and run it again:$other"; exit 1; fi
   awk '$1 != "P" { seen[$1, $2, $4]; if ($1 == "N") two[$2]; print; next }
     !(("A", $2, $4) in seen) || ($2 in two) && !(("S", $2, $4) in seen) { print "U", $2, $4, ($2 in two) && ((("A", $2, $4) in seen) || (("S", $2, $4) in seen)) }' applied.txt | LC_ALL=C sort -s -k 1,4 > prices.txt
   # The intervals without a price, but not those that are set aside.
   oc get gpuusagerecords.opengpuaas.io -n opengpuaas -o go-template='{{range .items}}{{$r := .spec}}{{range .spec.intervals}}{{$start := .start}}{{$no := or .costPerGBHour .costPerCardHour .undated .wrongEnd}}{{range $r.overruns}}{{if eq .start $start}}{{$no = true}}{{end}}{{end}}{{if not $no}}I {{$r.pool}} {{.start}} {{or .end "open"}} {{$r.reservation.namespace}}/{{$r.reservation.name}} {{.team}} {{$r.memory}} {{or $r.cards 0}} {{or .level "-"}} {{or .discountPercent "-"}} {{or .pausedCards 0}}{{"\n"}}{{end}}{{end}}{{end}}' > intervals.txt
   cat prices.txt intervals.txt | awk -v backup="$END" -v now="$NOW" '
     function sec(t, a, y, m) { split(t, a, /[-T:Z]/); y = a[1]; m = a[2] - 3; if (m < 0) { m += 12; y-- }
       return (365 * y + int(y / 4) - int(y / 100) + int(y / 400) + int((153 * m + 2) / 5) + a[3]) * 86400 + a[4] * 3600 + a[5] * 60 + a[6] }
     function gi(q, f) { f = q; sub(/^[0-9.]+/, "", f)
       return q * (f == "Ki" ? 2 ^ -20 : f == "Mi" ? 2 ^ -10 : f == "Gi" ? 1 : f == "Ti" ? 2 ^ 10 : f == "Pi" ? 2 ^ 20 : (f == "k" ? 1e3 : f == "M" ? 1e6 : f == "G" ? 1e9 : f == "T" ? 1e12 : f == "P" ? 1e15 : 1) / 2 ^ 30) }
     # As the product: a price whose currency was not known costs an hour only where that is less than by the price before, in the
     # currency of that one; with no price before, nothing. No price at all is the least.
     function settle(l, i, k, cost, least) {
       unread[l] = "~"
       for (i = 1; i <= n[l, $2]; i++) {
         cost = $8 > 0 && card[l, $2, i] != "none" ? $8 * card[l, $2, i] : gb[l, $2, i] != "none" ? gi($7) * gb[l, $2, i] : "none"
         if (cost != "none" && (l, $2, i, $9) in factor) cost *= factor[l, $2, i, $9]
         if (waits[l, $2, i]) {
           if (!k) { if (unread[l] == "~") unread[l] = from[l, $2, i]; continue }
           if (least == "none" || cost != "none" && cost + 0 >= least + 0) continue }
         least = cost; k++; at[l, k] = i; pay[l, k] = cost; since[l, k] = from[l, $2, i]; in_[l, k] = waits[l, $2, i] ? in_[l, k - 1] : unit[l, $2, i] }
       since[l, k + 1] = "~" }
     # As the product, of two lists: nothing where one of them has no price, else the lower amount, and 0 is lower than any other in
     # any currency; of two amounts above 0 in two currencies the older price.
     function lower(x, y, p, q) { p = pay["A", x]; q = pay["S", y]
       if (!x || !y || p == "none" || q == "none") return ""
       if (in_["A", x] != in_["S", y] && p + 0 > 0 && q + 0 > 0) return since["S", y] < since["A", x] ? "S" : "A"
       return q + 0 < p + 0 ? "S" : "A" }
     # why: what the list l has until e, x its price in force.
     function why(l, x, e) { return x ? (pay[l, x] == "none" ? "no price for this size" : "") : unread[l] < e ? "a price whose currency was not read, and none before it" : "no price" }
     $1 == "L" { lost[$2]; next }
     $1 == "N" { two[$2]; next }
     $1 == "U" { if ($3 < now) unused = unused "NOT USED  pool " $2 ": the price from " $3 ", because the controller had not applied it at the backup" ($4 ? " by one of its two clocks" : "") "\n"; next }
     $1 != "I" { i = ++n[$1, $2]; from[$1, $2, i] = $3; gb[$1, $2, i] = $5; card[$1, $2, i] = $6; waits[$1, $2, i] = $7 == "?"; unit[$1, $2, i] = $7 == "units" ? "cost units" : $7
       for (j = 8; j <= NF; j++) { split($j, f, "="); factor[$1, $2, i, f[1]] = f[2] }; next }
     !($2 in lost) { next }
     $8 > 0 && $11 > 0 { # cards whose billing was paused: the size without them
         if ($11 >= $8) next
         size = $7; sub(/^[0-9.]+/, "", size); $7 = $7 / $8 * ($8 - $11) size; $8 -= $11 }
     { a = $3 < backup ? backup : $3; b = $4 == "open" ? now : $4
       # The steps: from start[j] on, the price which[j] of the list by[j], "" for nothing, and why.
       settle("A"); since["S", 1] = "~"; if ($2 in two) settle("S")
       m = 1; start[1] = by[1] = ""; which[1] = x = y = 0; xs[1] = ys[1] = 0
       while ((d = since["A", x + 1] < since["S", y + 1] ? since["A", x + 1] : since["S", y + 1]) != "~") {
         while (since["A", x + 1] == d) x++
         while (since["S", y + 1] == d) y++
         l = $2 in two ? lower(x, y) : pay["A", x] == "none" ? "" : "A"; k = l == "A" ? x : l == "S" ? y : 0
         if (l == "" || by[m] != l || which[m] != k) { start[++m] = d; by[m] = l; which[m] = k; xs[m] = x; ys[m] = y } }
       for (j = 1; j <= m; j++) {
         l = by[j]; i = at[l, which[j]]; s = start[j] > a ? start[j] : a; e = j < m && start[j + 1] < b ? start[j + 1] : b
         if (s >= e) continue
         hours = sprintf("%s, team %s: %s to %s, %.4f hours", $5, $6, s, e, (sec(e) - sec(s)) / 3600)
         if (l == "") { what = why("A", xs[j], e); if ($2 in two) { if (what == "") what = why("S", ys[j], e); what = what ", by one of the two clocks at least" }
           print "NOT CHARGED  " hours ": the pool had " what; continue }
         if ($4 == "open" && e == now) { print "NOT YET  " $5 ": still without a price, pool " $2; wait = 1; continue }
         # As the product: whole cards pay the card price when there is one, all else the GB price; never both.
         if ($8 > 0 && card[l, $2, i] != "none") what = $8 " whole cards, saved price " card[l, $2, i] " a card-hour"
         else what = "memory " $7 ", saved price " gb[l, $2, i] " a GB-hour"
         if ((l, $2, i, $9) in factor) what = what ", x " factor[l, $2, i, $9] " for level " $9
         if ($10 != "-") what = what ", " $10 " % off"
         print "BY HAND  " hours ", " what ", in " in_[l, which[j]]
       } }
     END { printf "%s", unused; print wait ? "STOPPED: give these pools their price, or wait a minute, and run it again" : "DONE"; exit wait }' | tee unpriced.txt
   EOF
   ```

   ```sh
   bash unpriced.sh
   ```

   When it says "DONE", bill exactly these hours by hand, at the saved price and in the currency shown, and no others: from the end of each line on, the product bills the hold itself. A price whose currency was not known is listed only where it costs less than the price before it, in the currency of that one, as the product charges it. Do not bill the hours of a "NOT CHARGED" line: the product charged nothing for them, and the line says why. A price that nobody could read, with none before it, and a price that only the settings have do not prove what was owed; "NOT USED" names the second kind. The amount of a line is its hours times its whole cards, or its memory in Gi (one GB of the bill is 1 Gi), times the price, times the number after "x", less the "% off", when there are any. Cards whose billing was paused are already left out of it. A line shows the last discount in the record of the reservation. When step 4 named a period of that team, bill the hours of that period with the discount "at the backup", whatever the line shows. When step 4 named nothing and an `effectiveFrom` in `status.appliedDiscounts` of the `GPUTeam` lies inside the line, bill the hours before it with the discount in force before it. "NOT YET" can stay for a reservation with the warning `SplitsExhausted`: its record is full and takes no price any more, so bill its hours without a price by hand once it has ended. The export has the same hours as rows without a price. When the prices of a pool were stored by two clocks that differed, its lines are what the product charges by both: nothing where one of the two lists has no price for that size, else the lower price for that size and level, and 0 is lower than any other amount, in any currency; of two amounts above 0 in two currencies the one that counts since longer. Leave a line out when its row in the export says `impossible_hours` or `wrong_dates`.
11. Export the last closed month from **Usage and billing** and compare it with the file you kept. They differ only by reservations that were still held at the backup, and by the column `flag`: it says `not_checked` for a restored record, because the time its bill was closed is not kept. Its hours are charged as recorded. **A row that said `impossible_hours` in the file you kept can be charged now: leave it out in your billing system.** What the record itself says (undated, a wrong end, a finding kept in it) stays not charged.

   One hold can have several parts with a gap of time between them, when the clocks of two controllers differed. The hours of the gap belong to nobody. The restore keeps the parts as they are; do not join them or fill the gap in your billing system either.
12. On a new cluster, set the team, level and organisation labels of the namespaces now. Users can reserve again.

A large file takes time: about 1,000 ended records in 13 seconds on our test machine, and a few seconds for each record that had not ended.

**Not restored:**

- the hours after the last backup of a reservation that is gone: its record is closed at the time of the backup, and the report marks this end as estimated;
- a reservation that was made and ended after the last backup, when its record was lost: nothing shows it;
- the hours from the backup until a reservation lost its GPU, when it still exists and its record was lost: they are neither in `by-hand.txt` nor in the export;
- the moment of a change of team, organisation or service level between the backup and the restore, when the record was lost and added again: the new one counts from the restore, the hours before go to the old one. A new price counts from its own time;
- the reservations (users reserve again), the usage charts, and the change history of pools and teams.
