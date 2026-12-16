<!-- Optional. Copy to .github/ai-review-architecture.md to replace the generated architecture brief. -->
- ms-order: TMS Delivery service (orders, delivery plans, manifests).
- Layers: `internal/handler` (Gin, request validation, swagger) > `internal/service` (business rules, transactions) > `internal/repository` (sqlc queries). Handlers never call repositories directly.
- Errors: wrap with `apperrors`; handlers map them to HTTP codes in one place.
- Auth: every route goes through lib-auth (RBAC 2.0) middleware; fleet scope is enforced in queries.
- DB: PostgreSQL via sqlc, reads through SmartDB (replica) unless read-after-write; soft delete with `deleted_at`.
- Events: order state changes publish to Kafka; consumers must be idempotent.
