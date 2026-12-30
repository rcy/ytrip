watch:
	air

dbuild:
	docker build --progress=plain -t ytrip .
drun:
	mkdir -p data
	docker run --rm -p 18080:8080 -v "$(PWD)/data":/data ytrip
