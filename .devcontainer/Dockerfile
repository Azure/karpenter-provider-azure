FROM mcr.microsoft.com/oss/go/microsoft/golang:1.27-bookworm@sha256:7bb5cfcc2d9285e0f1de56d6fa27656610ba153b7af4c2a02eaa8b6cc1d227e4

# [Optional] Uncomment this section to install additional OS packages.
# graphviz for pprof
RUN apt-get update && export DEBIAN_FRONTEND=noninteractive \
    && apt-get -y install --no-install-recommends graphviz
