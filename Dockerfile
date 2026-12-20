# Builds the plugin with Nakama's own toolchain and puts it in a Nakama image.
# The plugin builder and the server must be the same Nakama version.
ARG NAKAMA_VERSION=3.43.1

FROM heroiclabs/nakama-pluginbuilder:${NAKAMA_VERSION} AS builder

ENV GO111MODULE=on
ENV CGO_ENABLED=1

WORKDIR /backend
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY splattervault ./splattervault

RUN go build -trimpath -buildmode=plugin -o ./backend.so

FROM heroiclabs/nakama:${NAKAMA_VERSION}

COPY --from=builder /backend/backend.so /nakama/data/modules/
