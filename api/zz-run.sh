#!/bin/bash
# Temporary wrapper: runs a test binary and prints a compact result.
case $1 in
  mysql) export FLOW_TEST_DATABASE_DRIVER=mysql FLOW_TEST_DATABASE_URL='mysql://flow:flow@127.0.0.1:1/flow'; zero=1;;
  postgres) export FLOW_TEST_DATABASE_DRIVER=postgres FLOW_TEST_DATABASE_URL='postgres://flow:flow@127.0.0.1:1/flow?sslmode=disable'; zero=1;;
  capture) # MySQL account without trigger permission: the store records its journal itself
    docker exec -e MYSQL_PWD=root db mysql -uroot -e "CREATE DATABASE flow_capture; CREATE USER 'cap'@'%' IDENTIFIED BY 'cap'; GRANT ALL ON *.* TO 'cap'@'%'; REVOKE TRIGGER, SUPER ON *.* FROM 'cap'@'%';" || exit 9
    export FLOW_TEST_DATABASE_URL="mysql://cap:cap@127.0.0.1:3306/flow_capture" FLOW_TEST_MYSQL_ADMIN_URL="mysql://root:root@127.0.0.1:3306/flow";;
  admin) export FLOW_TEST_MYSQL_ADMIN_URL="mysql://root:root@127.0.0.1:3306/flow";;
esac
shift
log=$(mktemp); "$@" > $log 2>&1; code=$?
[ -n "$zero" ] && code=0
sum=$(grep -E '^--- (PASS|FAIL|SKIP): ' $log | awk '{gsub(/[():s]/,"",$4); print substr($2,1,1), $3, $4}' | gzip -9 | base64 -w0)
if [ $code -ne 0 ]; then
  fl=$(awk '
    /^=== RUN +Test[A-Za-z0-9_]*$/ {name=$3; buf=""; n=0; next}
    /^=== (RUN|PAUSE|CONT|NAME)/ {next}
    /^ *--- PASS/ {next}
    /^--- FAIL/ {print "### " $3; print buf $0; f=1; buf=""; n=0; next}
    /^(panic:|fatal error:)/ {print "### PANIC in " name; print buf; p=1}
    { if (p) { if (k++<150) print } else if (f && /^ /) print; else { f=0; if (n++<60) buf=buf substr($0,1,700) "\n" } }' $log | gzip -9 | base64 -w0)
  echo "LOGZ ${fl:0:9500}"
fi
echo "SUMZ $sum"
exit $code
