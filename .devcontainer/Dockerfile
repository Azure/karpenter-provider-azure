FROM mcr.microsoft.com/oss/go/microsoft/golang:1.27-bookworm@sha256:e5c7cad1bddc821b5af5ac8a66808e97840c3ef6533317f8b70df8c38cf6b3cb

# [Optional] Uncomment this section to install additional OS packages.
# graphviz for pprof
RUN apt-get update && export DEBIAN_FRONTEND=noninteractive \
    && apt-get -y install --no-install-recommends graphviz
