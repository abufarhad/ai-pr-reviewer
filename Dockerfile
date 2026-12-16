FROM golang:1.23-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /ai-pr-reviewer .

FROM gcr.io/distroless/static
COPY --from=build /ai-pr-reviewer /ai-pr-reviewer
EXPOSE 8080
ENTRYPOINT ["/ai-pr-reviewer", "mcp", "-http", ":8080"]
