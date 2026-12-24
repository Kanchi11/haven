#!/bin/sh
# The failover demo: steady traffic to an app through the load balancer
# while the machine leading the control plane is terminated. Prints the
# load generator's count of failed requests at the end.
#
# Run from the repository root, after the steps in infra/aws-ha/README.md:
#   DOMAIN=<the domain you applied with> infra/aws-ha/failover-demo.sh
# Needs: aws CLI signed in, terraform outputs, bin/haven and bin/haven-load.
set -eu
: "${DOMAIN:?set DOMAIN, e.g. 3-14-15-92.sslip.io}"
APP="${APP:-notes}"
SECONDS_TOTAL="${SECONDS_TOTAL:-180}"
RATE="${RATE:-30}"  # under the router's default limit of 50 requests a second per person and app
REGION="${REGION:-us-east-2}"
TF="terraform -chdir=infra/aws-ha"
TG=$($TF output -raw leader_target_group)
export HAVEN_SERVER="http://api.$DOMAIN" HAVEN_LOGIN_URL="http://login.$DOMAIN"
TOKEN=$(./bin/haven token)

leader() {
  aws elbv2 describe-target-health --region "$REGION" --target-group-arn "$TG" \
    --query 'TargetHealthDescriptions[?TargetHealth.State==`healthy`].Target.Id' --output text
}

first=$(leader)
[ -n "$first" ] || { echo "no healthy leader yet; wait a minute and retry" >&2; exit 1; }
echo "leader: $first"
echo "sending $RATE requests/s to $APP for $SECONDS_TOTAL s"
./bin/haven-load -url "http://$APP.$DOMAIN/" -header "Authorization: Bearer $TOKEN" \
  -rate "$RATE" -d "${SECONDS_TOTAL}s" -c 32 > /tmp/haven-failover.txt &
load=$!
sleep 40
echo "$(date -u +%H:%M:%S) terminating the leader $first"
aws ec2 terminate-instances --region "$REGION" --instance-ids "$first" --query 'TerminatingInstances[0].CurrentState.Name' --output text
for _ in $(seq 1 60); do
  now=$(leader)
  if [ -n "$now" ] && [ "$now" != "$first" ]; then
    echo "$(date -u +%H:%M:%S) new leader: $now"
    break
  fi
  sleep 2
done
wait "$load"
echo "--- load generator ---"
cat /tmp/haven-failover.txt
