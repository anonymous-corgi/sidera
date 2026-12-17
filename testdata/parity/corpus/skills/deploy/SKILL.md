---
name: deploy
description: Production release workflow and automated rollback procedure for stateless services.
tags: [release, operations, canary]
aliases: [deploy-skill, release-flow]
---
# Deploy Workflow

Follow this skill before promoting builds to production clusters.
Review the [rollback checklist](references/rollback-checklist.md) and verify [[cluster-topology]] health first.
Run Go integration smoke tests and QA verification before shifting canary traffic.
