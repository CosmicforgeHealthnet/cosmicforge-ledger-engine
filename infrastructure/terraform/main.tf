terraform {
  required_version = ">= 1.8.0"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
  }
}
variable "region" { type = string }
variable "environment" {
  type = string
  validation {
    condition     = contains(["staging", "production"], var.environment)
    error_message = "Use a separate state and account for staging and production."
  }
}
variable "expected_account_id" { type = string }
variable "repository_name" { type = string }
provider "aws" {
  region              = var.region
  allowed_account_ids = [var.expected_account_id]
  default_tags {
    tags = {
      Application = "CosmicForge-CUFS"
      Environment = var.environment
      ManagedBy   = "Terraform"
    }
  }
}
resource "aws_kms_key" "platform" {
  description             = "CUFS ${var.environment} infrastructure encryption"
  enable_key_rotation     = true
  deletion_window_in_days = 30
}
resource "aws_ecr_repository" "release" {
  name                 = var.repository_name
  image_tag_mutability = "IMMUTABLE"
  force_delete         = false
  encryption_configuration {
    encryption_type = "KMS"
    kms_key         = aws_kms_key.platform.arn
  }
  image_scanning_configuration { scan_on_push = true }
}
resource "aws_ecs_cluster" "core" {
  name = "cufs-${var.environment}"
  setting {
    name  = "containerInsights"
    value = "enabled"
  }
}
resource "aws_cloudwatch_log_group" "api" {
  name              = "/cufs/${var.environment}/api"
  retention_in_days = 90
}
resource "aws_cloudwatch_log_group" "worker" {
  name              = "/cufs/${var.environment}/worker"
  retention_in_days = 90
}
output "cluster_name" { value = aws_ecs_cluster.core.name }
output "repository_url" { value = aws_ecr_repository.release.repository_url }
