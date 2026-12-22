# Backup and restore

<!-- part 602 -->
## Back up and restore the billing records

Each `GPUUsageRecord` object in the application namespace holds the times, the size, the team and the price of one reservation. These records alone give the same bills again. The files of **Usage and billing** are for your billing system: they cannot be restored. A backup of the cluster's etcd holds the records too, but restoring it takes the whole cluster back to that moment.

The commands need `oc` and bash. They use the application namespace `opengpuaas`.

### Save the records every day

What is not saved is lost: a daily backup loses at most a day of bills.

1. Use a new folder that only administrators can read: the files name teams, namespaces and reservations. They hold no password. As a portal administrator (`opengpuaas-admin`) or a cluster administrator:

   ```sh
   oc get gpuusagerecords.opengpuaas.io -n opengpuaas -o yaml > billing-records.yaml && date -u +%Y-%m-%dT%H:%M:%SZ > backup-time.txt
   oc get gpuusagerecords.opengpuaas.io -n opengpuaas -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.labels}{"\t"}{.spec}{"\n"}{end}' > billing-records.txt
   oc get gpupools.opengpuaas.io -o jsonpath='{range .items[*]}{.metadata.name}{"\t{\"spec\":"}{.spec}{"}\n"}{end}' > pools.txt
   oc get gputeams.opengpuaas.io -o yaml > teams.yaml
   ```

2. Check that no command printed an error, and count the records: `grep -c . billing-records.txt`.
3. As a cluster administrator, and again after each change of a setting or a namespace label:

   ```sh
   oc get configmap opengpuaas-policy-params -n opengpuaas -o yaml > settings.yaml
   oc get namespaces --show-labels > namespaces.txt
   ```

   Keep your overlay or your `OpenGPUaaS` object too: the installation needs it.
4. Copy the folder off the cluster, and keep a checksum of the files in another place. Whoever changes a file changes the bills.
5. Each month, export the month that ended from **Usage and billing** and keep the file: it proves a restore.

### Restore them

Only a cluster administrator can. A record that is still in the cluster is never changed by these steps. Finish them before users come back.

1. On a new cluster, install the same version, in the same namespace, with the saved settings. In every case check the retention, in months. It must be at least the saved one: the controller deletes older records 10 minutes after it starts, then every day.

   ```sh
   oc get configmap opengpuaas-policy-params -n opengpuaas -o jsonpath='{.data.billingRetentionMonths}'
   ```

2. Check that the file holds billing records only. This must print nothing:

   ```sh
   oc create --dry-run=client -o name -f billing-records.yaml | grep -v '^gpuusagerecord.opengpuaas.io/'
   ```

3. When the pools and teams are lost too: the controller has made the pools again, open to every team and without a price. Put their settings back, then the teams, then the team, level and organisation labels of the namespaces. A price counts again only from this moment.

   ```sh
   while IFS=$'\t' read -r name spec; do oc patch gpupools.opengpuaas.io "$name" --type=merge -p "$spec" < /dev/null; done < pools.txt
   oc create --validate=strict -f teams.yaml
   ```

4. Create the records that had ended, then the others. "AlreadyExists" means that the record is still there and was kept. At any other error, stop and correct it. Never leave out `--validate=strict`: without it, what this version does not know is lost without a word.

   ```sh
   oc create --validate=strict -f billing-records.yaml -l 'billing.opengpuaas.io/end-month!=open'
   oc create --validate=strict -f billing-records.yaml -l 'billing.opengpuaas.io/end-month=open'
   ```

5. At once, close the records whose reservation no longer exists: until then they are billed. `END` is the time of the backup; put a later time there if you know when the reservations ended. A closed record is final, so check `END` first. The report marks these ends as estimated.

   ```sh
   NS=opengpuaas END=$(cat backup-time.txt) R=gpuusagerecords.opengpuaas.io
   oc get $R -n "$NS" -l billing.opengpuaas.io/end-month=open -o go-template='{{range .items}}{{$end := "open"}}{{range .spec.intervals}}{{if .end}}{{$end = .end}}{{else}}{{$end = "open"}}{{end}}{{end}}{{.metadata.name}} {{.spec.reservation.namespace}} {{.spec.reservation.name}} {{len .spec.intervals}} {{$end}}{{"\n"}}{{end}}' > open.txt
   while read -r uid rns name n last; do
     live=$(oc get gpureservations.opengpuaas.io "$name" -n "$rns" --ignore-not-found -o jsonpath='{.metadata.uid}' < /dev/null) || { echo "cannot read $rns/$name: stopped"; break; }
     if [ "$live" = "$uid" ]; then echo "$rns/$name still exists: kept open"; continue; fi
     i=$((n - 1)); close=""; month=${last:0:7}
     if [ "$last" = open ]; then
       month=${END:0:7}
       close="{\"op\":\"add\",\"path\":\"/spec/intervals/$i/end\",\"value\":\"$END\"},{\"op\":\"add\",\"path\":\"/spec/intervals/$i/closeReason\",\"value\":\"Orphaned\"},"
     fi
     oc patch $R "$uid" -n "$NS" --type=json -p "[$close{\"op\":\"add\",\"path\":\"/spec/endReason\",\"value\":\"Orphaned\"},{\"op\":\"replace\",\"path\":\"/metadata/labels/billing.opengpuaas.io~1end-month\",\"value\":\"$month\"}]" < /dev/null
   done < open.txt
   ```

6. When the second command of step 4 said "AlreadyExists" for a reservation that still exists, the controller has written its record again, without its past. Put the saved one back, one at a time. `<record>` is the name in that message. If the second command is refused again for it, repeat both.

   ```sh
   oc delete gpuusagerecords.opengpuaas.io <record> -n opengpuaas
   oc create --validate=strict -f billing-records.yaml -l 'billing.opengpuaas.io/end-month=open'
   ```

7. Restart the controller, so that the metrics count the records:

   ```sh
   oc rollout restart deployment/opengpuaas-controller -n opengpuaas
   ```

8. Check that every record that had ended is there, unchanged. The last command must print nothing:

   ```sh
   oc get gpuusagerecords.opengpuaas.io -n opengpuaas -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.metadata.labels}{"\t"}{.spec}{"\n"}{end}' | sort > after.txt
   grep '"endReason"' billing-records.txt | sort | comm -23 - after.txt
   ```

9. Export the last closed month from **Usage and billing** and compare it with the file you kept: the two are the same, except for reservations closed in step 5.

A large file takes time: about 1,000 records in 13 seconds on our test machine.

**Not restored:** the hours after the last backup, the reservations (users reserve again), and the usage charts.
