# The container image (deploy/haven.Dockerfile), for the Helm chart or for
# running Haven's programs as containers. Untagged images expire.
resource "aws_ecr_repository" "haven" {
  name                 = "haven"
  image_tag_mutability = "IMMUTABLE"
  force_delete         = true
  image_scanning_configuration {
    scan_on_push = true
  }
}

resource "aws_ecr_lifecycle_policy" "haven" {
  repository = aws_ecr_repository.haven.name
  policy = jsonencode({
    rules = [{
      rulePriority = 1
      description  = "Keep the last 10 images"
      selection    = { tagStatus = "any", countType = "imageCountMoreThan", countNumber = 10 }
      action       = { type = "expire" }
    }]
  })
}
