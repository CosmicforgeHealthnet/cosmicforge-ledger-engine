#!/usr/bin/env bash
set -euo pipefail
: "${CUFS_IMAGE:?}" "${APP_ENV:?}" "${ECS_CLUSTER:?}" "${ECS_API_SERVICE:?}" "${ECS_WORKER_SERVICE:?}" "${ECS_MIGRATION_FAMILY:?}" "${HEALTH_URL:?}"
[[ "$CUFS_IMAGE" =~ ^[a-zA-Z0-9./:_-]+@sha256:[a-f0-9]{64}$ ]]
[[ "$APP_ENV" == staging || "$APP_ENV" == production ]]
[[ "$HEALTH_URL" == https://* ]]
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
service_td(){ aws ecs describe-services --cluster "$ECS_CLUSTER" --services "$1" --query 'services[0].taskDefinition' --output text; }
old_api="$(service_td "$ECS_API_SERVICE")"; old_worker="$(service_td "$ECS_WORKER_SERVICE")"
[[ "$old_api" == arn:* && "$old_worker" == arn:* ]]
register(){
 local previous="$1" name="$2" file="$tmp/$2.json"
 aws ecs describe-task-definition --task-definition "$previous" --query taskDefinition --output json > "$file"
 # Verify tasks are configured for this deployment, sandbox-only, private and non-root before promotion.
 jq -e --arg n "$name" --arg env "$APP_ENV" '
  .networkMode=="awsvpc" and
  ([.containerDefinitions[] | select(.name==$n)]|length)==1 and
  ([.containerDefinitions[] | select(.name==$n) | (.readOnlyRootFilesystem==true and .user=="65532:65532" and ((.privileged // false)==false) and ([.environment[]? | select(.name=="APP_ENV" and .value==$env)]|length)==1 and ([.environment[]? | select(.name=="ENABLE_LIVE_PAYMENTS" and .value=="false")]|length)==1 and ([.environment[]? | select(.name=="LOCAL_AUTH" and .value=="false")]|length)==1 and ([.secrets[]? | select(.name=="DATABASE_URL")]|length)==1)]|all)
 ' "$file" >/dev/null
 jq --arg n "$name" --arg image "$CUFS_IMAGE" '
  del(.taskDefinitionArn,.revision,.status,.requiresAttributes,.compatibilities,.registeredAt,.registeredBy,.deregisteredAt) |
  .containerDefinitions |= map(if .name==$n then .image=$image else . end)
 ' "$file" > "$file.new"
 aws ecs register-task-definition --cli-input-json "file://$file.new" --query taskDefinition.taskDefinitionArn --output text
}
api="$(register "$old_api" api)"
worker="$(register "$old_worker" worker)"
migration="$(register "$ECS_MIGRATION_FAMILY" migrate)"
net="$(aws ecs describe-services --cluster "$ECS_CLUSTER" --services "$ECS_API_SERVICE" --query 'services[0].networkConfiguration' --output json)"
jq -e '.awsvpcConfiguration.assignPublicIp=="DISABLED"' <<< "$net" >/dev/null
worker_net="$(aws ecs describe-services --cluster "$ECS_CLUSTER" --services "$ECS_WORKER_SERVICE" --query 'services[0].networkConfiguration' --output json)"
jq -e '.awsvpcConfiguration.assignPublicIp=="DISABLED"' <<< "$worker_net" >/dev/null
task="$(aws ecs run-task --cluster "$ECS_CLUSTER" --task-definition "$migration" --launch-type FARGATE --network-configuration "$net" --count 1 --query 'tasks[0].taskArn' --output text)"
[[ "$task" == arn:* ]]
aws ecs wait tasks-stopped --cluster "$ECS_CLUSTER" --tasks "$task"
code="$(aws ecs describe-tasks --cluster "$ECS_CLUSTER" --tasks "$task" --query 'tasks[0].containers[?name==`migrate`].exitCode | [0]' --output text)"
[[ "$code" == 0 ]]
rollback(){
 echo "Deployment failed; restoring previous image task definitions. Schema remains forward-only."
 aws ecs update-service --cluster "$ECS_CLUSTER" --service "$ECS_WORKER_SERVICE" --task-definition "$old_worker" >/dev/null || true
 aws ecs update-service --cluster "$ECS_CLUSTER" --service "$ECS_API_SERVICE" --task-definition "$old_api" >/dev/null || true
}
trap 'rollback; rm -rf "$tmp"' ERR
aws ecs update-service --cluster "$ECS_CLUSTER" --service "$ECS_WORKER_SERVICE" --task-definition "$worker" >/dev/null
aws ecs wait services-stable --cluster "$ECS_CLUSTER" --services "$ECS_WORKER_SERVICE"
[[ "$(service_td "$ECS_WORKER_SERVICE")" == "$worker" ]]
aws ecs update-service --cluster "$ECS_CLUSTER" --service "$ECS_API_SERVICE" --task-definition "$api" >/dev/null
aws ecs wait services-stable --cluster "$ECS_CLUSTER" --services "$ECS_API_SERVICE"
[[ "$(service_td "$ECS_API_SERVICE")" == "$api" ]]
curl --fail --silent --show-error --retry 5 --max-time 10 "$HEALTH_URL/health/ready" | jq -e '.status=="ready"'
curl --fail --silent --show-error --max-time 10 "$HEALTH_URL/v1/capabilities" | jq -e --arg e "$APP_ENV" '.live_enabled==false and .deployment==$e'
trap - ERR
echo "Promoted verified digest to $APP_ENV (sandbox-only foundation)."
