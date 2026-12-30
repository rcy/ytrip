watch:
	air

dbuild:
	docker build -t ytrip .
drun:
	docker run --rm -p 18080:8080 -v ytrip-data:/data ytrip
