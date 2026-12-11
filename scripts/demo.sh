#!/bin/bash
# Walks through the product. Start `make dev` in another terminal first.
set -euo pipefail
api=${API:-http://127.0.0.1:8080}
run=$RANDOM$RANDOM # fresh ids, so the demo can be repeated

call() { # token method path [body]
  curl -sS --fail-with-body -X "$2" "$api$3" -H "Authorization: Bearer $1" ${4:+-d "$4"}
}
field() { python3 -c 'import json,sys; d=json.load(sys.stdin)
for k in sys.argv[1].split("."): d = d[int(k)] if k.isdigit() else d[k]
print(d)' "$1"; }
pretty() { python3 -m json.tool --indent 2; }
say() { printf '\n\033[1m%s\033[0m\n' "$*"; }
event() { # id user text
  printf '{"id":"%s-%s","type":"comment","room_id":"room-%s","user_id":"%s-%s","text":"%s"}' "$run" "$1" "$run" "$2" "$run" "$3"
}

say "1. Three comments arrive: a friendly one, a disguised scam, and a threat"
call service-token POST /v1/events "{\"events\":[$(event 1 fan 'love this song!'),$(event 2 scammer 'get FR33 c.0.i.n.s now'),$(event 3 troll 'i know where you live')]}"
sleep 1

say "2. The scam was struck by the machine (a first offence, so only a warning)"
call service-token GET "/v1/users/scammer-$run/strikes" | pretty

say "3. The threat needs a human. Alice claims the most urgent case"
case=$(call alice-token POST /v1/cases/claim)
[ -n "$case" ] || { echo "the queue is empty"; exit 1; }
echo "$case" | pretty

say "4. Alice confirms it, and the account is muted at once"
call alice-token POST "/v1/cases/$(echo "$case" | field id)/resolve" "{\"lease_token\":\"$(echo "$case" | field lease_token)\",\"verdict\":\"violation\"}"
user=$(echo "$case" | field user_id)
call service-token GET "/v1/users/$user/permissions" | pretty

say "5. The user appeals. Alice issued the strike, so Alice may not judge the appeal"
strike=$(call service-token GET "/v1/users/$user/strikes" | field strikes.0.id)
appeal=$(call service-token POST "/v1/strikes/$strike/appeals" "{\"user_id\":\"$user\",\"reason\":\"it was a song lyric\"}" | field appeal_id)
call alice-token POST "/v1/appeals/$appeal/decide" '{"verdict":"upheld"}' || true

say "6. Bob overturns it, and the permissions come back"
call bob-token POST "/v1/appeals/$appeal/decide" '{"verdict":"overturned"}'
call service-token GET "/v1/users/$user/permissions" | pretty

say "7. How are the rules doing, and what would the candidate policy have done?"
call alice-token GET /v1/stats/rules | pretty
call alice-token GET /v1/stats/shadow | pretty
