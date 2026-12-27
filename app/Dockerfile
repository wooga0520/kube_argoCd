FROM golang:1.27-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /whoami-pod .

FROM scratch
COPY --from=build /whoami-pod /whoami-pod
ARG APP_VERSION=dev
ENV APP_VERSION=$APP_VERSION
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/whoami-pod"]
