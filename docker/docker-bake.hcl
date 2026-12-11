# Builds both Private VM images, full and slim, in one run. They share the
# Dockerfile's base stage, so it is built once. Run from the repository root:
#
#   TOOLSET_VERSION=$(cat docker/VERSION) docker buildx bake -f docker/docker-bake.hcl --load
#
# That loads retask-vm:latest (full) and retask-vm:slim. Name one target, e.g.
# `... --load slim`, to build only that image. Every variable below can be set
# from the environment.

variable "IMAGE_NAME" {
  default = "retask-vm"
}

variable "TOOLSET_VERSION" {
  default = "dev"
}

variable "BASE_IMAGE" {
  default = "ubuntu:latest"
}

group "default" {
  targets = ["full", "slim"]
}

target "_common" {
  context    = "docker"
  dockerfile = "Dockerfile"
  args = {
    BASE_IMAGE      = BASE_IMAGE
    TOOLSET_VERSION = TOOLSET_VERSION
  }
}

target "full" {
  inherits = ["_common"]
  target   = "full"
  tags     = ["${IMAGE_NAME}:latest"]
}

target "slim" {
  inherits = ["_common"]
  target   = "slim"
  tags     = ["${IMAGE_NAME}:slim"]
}
