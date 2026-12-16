<!-- Copy to .github/ai-review.md in a service repo. The reviewer adds it to its instructions. -->
- Services use Gin, PostgreSQL via sqlc, Kafka and Redis.
- Return errors through the `apperrors` package; never return raw DB errors to clients.
- Every new handler needs Swagger annotations and a permission check through lib-auth (RBAC 2.0).
- Queries must respect soft delete (`deleted_at IS NULL`) and fleet scope.
- Pass `context.Context` through to DB, Kafka and HTTP calls; no `context.Background()` inside request paths.
- Use SmartDB read routing: reads that must see a just-written row go to the primary.
- Atlas migrations must not lock large tables (create indexes CONCURRENTLY, add nullable columns first).
