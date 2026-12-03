# All resources are reconciled in-process (Terraform Plugin SDK / Framework
# no-fork architecture, see config/external_name.go: CLIReconciledExternalNameConfigs
# is empty), so neither the OpenTofu/Terraform CLI nor the native provider plugin
# is needed at runtime. Only the provider binary is shipped.
FROM alpine:3.24.4
RUN apk --no-cache add ca-certificates bash

ARG TARGETOS
ARG TARGETARCH

ENV USER_ID=65532

# No TERRAFORM_* env vars: the versions reported in User-Agents are derived
# by the binary itself (see cmd/provider/main.go).

COPY --chown=${USER_ID}:${USER_ID} bin/${TARGETOS}_${TARGETARCH}/provider /usr/local/bin/provider

USER ${USER_ID}
EXPOSE 8080

ENTRYPOINT ["provider"]
