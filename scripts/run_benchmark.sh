#!/usr/bin/env bash

set -o nounset

GIT_ROOT=$(cd "${BASH_SOURCE%/*}" && git rev-parse --show-toplevel)
source "${GIT_ROOT}/scripts/colors.sh"

echo -e "${GRN}Running benchmark${RST}"

root_path="${GIT_ROOT}/test/functional"
test_results_path="${root_path}/.results/reports"
benchmark_results_path="${root_path}/.results/benchmarks"

rm -rf "${test_results_path}"
rm -rf "${benchmark_results_path}"

mkdir -p "${test_results_path}"
mkdir -p "${benchmark_results_path}"
# Create coverage directory as jenkins user
mkdir -p "${GIT_ROOT}/coverage/binary"

all_compose_files="-f ${root_path}/docker-compose.anvil.yml -f ${root_path}/docker-compose.waku.yml"
identifier=${BUILD_ID:-$(git rev-parse --short HEAD)}
project_name="status-go-func-tests-${identifier}"
image_name="statusgo-${identifier}"

# Remove orphans
echo -e "${GRN}Cleanup old containers${RST}"
docker ps -a --filter "name=status-go-func-tests-${identifier}" --filter "status=exited" -q | xargs -r docker rm -f

# Build statusgo image
echo -e "${GRN}Building status-go${RST}"
docker build . \
  --build-arg "enable_go_cache=false" \
  --tag "${image_name}"

# Run docker
echo -e "${GRN}Running status-go external dependencies${RST}"
docker compose -p ${project_name} ${all_compose_files} up -d --build --remove-orphans

# Set up virtual environment
venv_path="${root_path}/.venv"

if [[ -d "${venv_path}" ]]; then
    echo -e "${GRN}Using existing virtual environment${RST}"
else
    echo -e "${GRN}Creating new virtual environment${RST}"
    python3 -m venv "${venv_path}"
fi

source "${venv_path}/bin/activate"

# Upgrade pip and install requirements
echo -e "${GRN}Installing dependencies${RST}"
pip install --upgrade pip
pip install -r "${root_path}/requirements.txt"

exit_code=0
for backend in go-waku logos-delivery; do
  results_dir="${benchmark_results_path}"
  [[ "${backend}" == "go-waku" ]] || results_dir="${benchmark_results_path}/${backend}"
  mkdir -p "${results_dir}"

  echo -e "${GRN}Running benchmark${RST} (${backend}), HEAD: $(git rev-parse HEAD)"
  pytest \
    -m benchmark \
    -c "${root_path}/pytest.ini" \
    --log-cli-level="INFO" \
    --docker_project_name="${project_name}" \
    --docker-image="${image_name}" \
    --messaging-backend="${backend}" \
    --benchmark-results-dir="${results_dir}" \
    --junit-prefix="${backend}" \
    --junitxml="${test_results_path}/report-${backend}.xml" \
    "${root_path}"
  backend_exit_code=$?

  if [[ "${backend}" == "go-waku" ]]; then
    exit_code=${backend_exit_code}
  elif [[ ${backend_exit_code} -ne 0 ]]; then
    echo -e "${YLW}Benchmark failed on ${backend} (exit code ${backend_exit_code})${RST}"
  fi
done

# Stop containers
echo -e "${GRN}Stopping docker containers${RST}"
docker compose -p ${project_name} ${all_compose_files} stop

# Cleanup containers
echo -e "${GRN}Removing docker containers${RST}"
docker compose -p ${project_name} ${all_compose_files} down

echo -e "${GRN}Testing finished${RST}"
exit $exit_code
