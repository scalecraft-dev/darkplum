# Offline providers for `terraform test` (shared by the generated variable
# tests and web_access.tftest.hcl). No AWS call is made and no credentials are
# needed. Mocked data sources that feed JSON or ARN-validated arguments return
# well-formed values.
mock_provider "aws" {
  mock_data "aws_iam_policy_document" {
    defaults = {
      json = "{\"Version\":\"2012-10-17\",\"Statement\":[]}"
    }
  }
  mock_data "aws_caller_identity" {
    defaults = {
      account_id = "123456789012"
      arn        = "arn:aws:iam::123456789012:user/mock"
    }
  }
  mock_data "aws_iam_session_context" {
    defaults = {
      issuer_arn = "arn:aws:iam::123456789012:role/mock"
    }
  }
  mock_data "aws_partition" {
    defaults = {
      partition  = "aws"
      dns_suffix = "amazonaws.com"
    }
  }
  mock_data "aws_region" {
    defaults = {
      name = "us-east-2"
    }
  }
  mock_data "aws_route53_zone" {
    defaults = {
      zone_id = "Z0PARENTMOCK"
    }
  }
}

mock_provider "random" {}

run "legacy_default" {
  command = plan
  assert {
    condition     = output.model_max_len == 8192
    error_message = "Installs without a context setting must retain 8192 tokens."
  }
}

run "configured_context" {
  command = plan
  variables {
    model_max_len = 32768
  }
  assert {
    condition     = output.model_max_len == 32768
    error_message = "The configured context must reach the deployment output."
  }
}

run "reject_zero_context" {
  command = plan
  variables {
    model_max_len = 0
  }
  expect_failures = [var.model_max_len]
}

run "reject_negative_context" {
  command = plan
  variables {
    model_max_len = -1
  }
  expect_failures = [var.model_max_len]
}

run "reject_fraction_context" {
  command = plan
  variables {
    model_max_len = 1.5
  }
  expect_failures = [var.model_max_len]
}
