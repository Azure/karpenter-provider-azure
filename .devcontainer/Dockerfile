FROM mcr.microsoft.com/oss/go/microsoft/golang:1.27-bookworm@sha256:b8df4a06616d5b23dae4f01279856d5024f1344b7a07fef6f6a95c2fd43d8093

# [Optional] Uncomment this section to install additional OS packages.
# graphviz for pprof
RUN apt-get update && export DEBIAN_FRONTEND=noninteractive \
    && apt-get -y install --no-install-recommends graphviz
