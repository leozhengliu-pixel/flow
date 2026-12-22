S=/private/tmp/claude-501/s/933733702553/scratchpad; n0=$(cat $S/h-*.log | grep -c "^exit\|died\|unreach")
for i in $(seq 16); do sleep 10; n=$(cat $S/h-*.log | grep -c "^exit\|died\|unreach"); [ $n -gt $n0 ] && break; done
for f in c1c c1g tipm tipg tipp side sidec tips; do echo "$f: $(grep -E '^exit|died|unreach|queued|top-level' $S/h-$f.log | tr '\n' ' ' | cut -c1-200)"; grep -E "^\s*--- FAIL|_test.go:[0-9]+:.*(FAIL|now reads|changed)" $S/h-$f.log | cut -c1-300 | head -8; done
