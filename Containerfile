# podcd, packaged as a container image.
#
# Build: podman build -t podcd:dev -f Containerfile .
# Run:   podman run --rm podcd:dev version

FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.26-alpine AS build
WORKDIR /src

ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
      -ldflags "-s -w -X github.com/podcd/podcd/internal/cli.Version=${VERSION}" \
      -o /out/podcd ./cmd/podcd
# Generated here, on the build platform: the script is the same for every architecture.
RUN go run ./cmd/podcd completion bash > /out/podcd.bash

FROM docker.io/library/debian:trixie-slim
LABEL org.opencontainers.image.source="https://github.com/podcd/podcd" \
      org.opencontainers.image.description="podcd agent and CLI" \
      org.opencontainers.image.licenses="MIT"
# systemd is here for its systemctl client and podman for its CLI
# both to talk to the *host's* podman/systemd --user session over mounted sockets -
# see examples/quadlet for running podcd itself this way.
# openssh-client: git fetches SSH repositories through ssh.
RUN apt-get update && \
    apt-get install -y --no-install-recommends git ca-certificates openssh-client systemd podman bash-completion && \
    rm -rf /var/lib/apt/lists/* && \
    useradd --create-home --uid 1000 podcd
COPY --from=build /out/podcd /usr/local/bin/podcd
# Tab completion in an interactive shell (podman exec -it podcd-agent bash), whatever the user's home.
COPY --from=build /out/podcd.bash /etc/bash_completion.d/podcd
RUN echo '. /usr/share/bash-completion/bash_completion' >> /etc/bash.bashrc
USER podcd
WORKDIR /home/podcd
ENTRYPOINT ["podcd"]
CMD ["--help"]
