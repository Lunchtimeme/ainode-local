FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod *.go ./
COPY web ./web
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /manager .

FROM ubuntu:26.04 AS nvidia
COPY --from=build /manager /manager
USER 1000:100
ENTRYPOINT ["/manager"]

FROM scratch AS minimal
COPY --from=build /manager /manager
USER 1000:100
ENTRYPOINT ["/manager"]
