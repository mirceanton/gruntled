# Where state is stored: "local" (in .state/) or "s3".
# For S3, credentials come from AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, and the bucket must already exist.
locals {
  type        = "local"
  s3_endpoint = "http://rustfs:9000"
  s3_bucket   = "gruntled-test"
}
