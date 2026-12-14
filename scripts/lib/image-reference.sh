#!/usr/bin/env bash
# shellcheck disable=SC2034

split_image_reference() {
  local reference="$1" last_component
  image_repository="${reference%%@*}"
  image_tag_value="" image_digest=""
  if [[ "${reference}" == *@* ]]; then
    image_digest="${reference#*@}"
    return 0
  fi
  last_component="${reference##*/}"
  if [[ "${last_component}" == *:* ]]; then
    image_repository="${reference%:*}"
    image_tag_value="${last_component##*:}"
  else
    image_tag_value=latest
  fi
}
