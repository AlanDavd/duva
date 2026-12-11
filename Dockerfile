FROM golang:1.26-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /duva ./cmd/duva

FROM gcr.io/distroless/static:nonroot
COPY --from=build /duva /usr/local/bin/duva
WORKDIR /work
ENTRYPOINT ["duva"]
CMD ["run"]
