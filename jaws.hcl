contract_version = "0.17.0"
project          = "beacon"

# JAWS's ECR Public repositories for Beacon's two images. Each release pushes
# both under its version tag.
resource "beacon" {
  uses        = "public-image"
  environment = "prod"
}

resource "postgres" {
  uses        = "public-image"
  environment = "prod"
}

job "publish" {
  inputs = { repository = ["beacon", "postgres"] }
}
