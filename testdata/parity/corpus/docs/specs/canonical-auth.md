---
title: Canonical Authentication Standard
summary: Authoritative token issuance and mTLS rotation requirements for all microservices.
canonical_status: canonical
authority_weight: 1.8
tags: [security, auth]
---
# Canonical Authentication Standard

All internal RPC endpoints require short-lived mTLS certificates and signed bearer tokens.
This canonical auth standard replaces older static API key guidance.
