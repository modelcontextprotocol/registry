FROM golang:1.26-trixie

# make test-unit normally starts PostgreSQL with Docker Compose. Use the same
# loopback credentials inside the offline container, without a Docker daemon.
RUN apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends postgresql \
    && rm -rf /var/lib/apt/lists/* \
    && service postgresql start \
    && runuser -u postgres -- psql -v ON_ERROR_STOP=1 -c "CREATE ROLE mcpregistry LOGIN CREATEDB CREATEROLE PASSWORD 'mcpregistry'" \
    && runuser -u postgres -- createdb -O mcpregistry mcp-registry \
    && service postgresql stop

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

# Build all three commands and compile the unit tests before losing network access.
ENV GOPROXY=off GOTOOLCHAIN=local
RUN make build publisher usage-collector \
    && go test -race -run '^$' ./internal/... ./cmd/... ./pkg/...
