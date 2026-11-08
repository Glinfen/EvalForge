import os

# Importing Harbor must not fetch a model cost map during no-model checks.
os.environ["LITELLM_LOCAL_MODEL_COST_MAP"] = "True"
