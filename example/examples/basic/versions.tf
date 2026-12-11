terraform {
  required_providers {
    local = {
      source  = "hashicorp/local"
      version = "= 2.9.1"
    }
    time = {
      source  = "hashicorp/time"
      version = "= 0.14.2"
    }
  }
}
