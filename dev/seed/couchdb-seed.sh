#!/bin/sh
# Seeds CouchDB once (see dev/compose.yaml): the system databases, a small
# shop (customers, products, orders) with a design document of views and a
# Mango index, and a partitioned events database.
#   URL, AUTH (user:password)
set -e
c() { curl -sS -f -u "$AUTH" -H 'Content-Type: application/json' "$@"; }
until c "$URL/_up" >/dev/null 2>&1; do sleep 2; done
for db in _users _replicator; do
  c -I "$URL/$db" >/dev/null 2>&1 || c -X PUT "$URL/$db" >/dev/null
done
if ! c -I "$URL/orders" >/dev/null 2>&1; then
  for db in customers products orders; do
    c -X PUT "$URL/$db" >/dev/null
    c -X POST "$URL/$db/_bulk_docs" --data-binary @/seed/couchdb/$db.json >/dev/null
  done
  c -X PUT "$URL/orders/_design/reports" --data-binary @/seed/couchdb/reports.json >/dev/null
  c -X POST "$URL/orders/_index" -d '{"index":{"fields":["status","placed_at"]},"ddoc":"idx-status","name":"by-status","type":"json"}' >/dev/null
  c -X PUT "$URL/events?partitioned=true" >/dev/null
  c -X POST "$URL/events/_bulk_docs" --data-binary @/seed/couchdb/events.json >/dev/null
fi
touch /tmp/ready
exec sleep infinity
