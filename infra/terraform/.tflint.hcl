# Built-in Terraform rules only, so tflint needs no plugin download.
plugin "terraform" {
  enabled = true
  preset  = "recommended"
}
