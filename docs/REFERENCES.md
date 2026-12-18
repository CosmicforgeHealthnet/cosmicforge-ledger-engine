# Engineering references reviewed
The architecture is original and follows the supplied confidential CosmicForge blueprints. Public reference concepts only:
- Stripe PaymentIntents: https://docs.stripe.com/payments/payment-intents (intent lifecycle, separate confirmation and final status).
- Stripe idempotent requests: https://docs.stripe.com/api/idempotent_requests (stable retry keys).
- TigerBeetle two-phase transfers: https://docs.tigerbeetle.com/coding/two-phase-transfers/ (pending reserve/post/void, immutable history; a future CUFS implementation gate).
- AWS transactional outbox: https://docs.aws.amazon.com/prescriptive-guidance/latest/cloud-design-patterns/transactional-outbox.html
- River transactional enqueue: https://riverqueue.com/docs/transactional-enqueueing and retries https://riverqueue.com/docs/job-retries
- Go vulnerability management: https://go.dev/doc/security/vuln/
- OWASP ASVS: https://owasp.org/projects/asvs/
- NIST SSDF: https://csrc.nist.gov/pubs/sp/800/218/final
- AWS ECS deployment failure detection: https://docs.aws.amazon.com/AmazonECS/latest/developerguide/deployment-failure-detection.html
No code from Stripe, TigerBeetle or other products is copied. Their operational models informed state design and future acceptance criteria; they are not dependencies.
