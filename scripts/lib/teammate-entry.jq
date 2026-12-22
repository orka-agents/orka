length == 2
and .[0].kind == "message"
and .[0].text == $text
and .[1].kind == "reply"
and (.[1].text | type == "string" and (gsub("\\s"; "") | length) > 0 and (ascii_downcase | contains($marker)))
