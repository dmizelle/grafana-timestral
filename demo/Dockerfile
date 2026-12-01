FROM golang:1.27-bookworm AS backend
WORKDIR /src
COPY plugin/go.* ./
RUN go mod download
COPY plugin/ ./
RUN arch=${TARGETARCH:-$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')} \
    && CGO_ENABLED=0 GOOS=linux GOARCH=$arch \
    go build -o /out/gpx_timestral_linux_$arch ./pkg/plugin

FROM node:22-bookworm-slim AS plugin
WORKDIR /plugin
COPY plugin/package*.json plugin/.npmrc ./
RUN npm ci
COPY plugin/ ./
RUN npm run build

FROM grafana/grafana:13.0.2
COPY --from=plugin /plugin/dist /opt/grafana/plugins/antoinerrr-timestral-datasource
COPY --from=backend /out/ /opt/grafana/plugins/antoinerrr-timestral-datasource/
ARG PROVISIONING_DIR=demo/provisioning
COPY ${PROVISIONING_DIR} /etc/grafana/provisioning
COPY demo/timestral.json /etc/grafana/dashboards/timestral.json
